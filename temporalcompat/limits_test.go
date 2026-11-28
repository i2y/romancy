package temporalcompat_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	querypb "go.temporal.io/api/query/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/temporalcompat"
)

const (
	limitBlobError = 2000
	limitBlobWarn  = 1000
	limitMemoError = 2000
	limitMemoWarn  = 1000
)

func newLimitEnv(t *testing.T, register func(worker.Registry)) *env {
	t.Helper()
	return newEnvWith(t, func(o *temporalcompat.Options) {
		o.BlobSizeLimitError = limitBlobError
		o.BlobSizeLimitWarn = limitBlobWarn
		o.MemoSizeLimitError = limitMemoError
		o.MemoSizeLimitWarn = limitMemoWarn
	}, worker.Options{}, register)
}

// payloadsOfSize returns one raw payload whose Payloads proto has exactly
// the requested wire size.
func payloadsOfSize(t *testing.T, size int) *commonpb.Payloads {
	t.Helper()
	for n := size; n >= 0; n-- {
		p := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte(strings.Repeat("x", n))}}}
		if proto.Size(p) == size {
			return p
		}
	}
	t.Fatalf("cannot make Payloads of proto size %d", size)
	return nil
}

func oversizedPayloads(t *testing.T) *commonpb.Payloads {
	t.Helper()
	return payloadsOfSize(t, limitBlobError+1)
}

func oversizedMemo() *commonpb.Memo {
	return &commonpb.Memo{Fields: map[string]*commonpb.Payload{
		"big": {Data: []byte(strings.Repeat("m", limitMemoError+100))},
	}}
}

func limitStartRequest(id, queue string, input *commonpb.Payloads, memo *commonpb.Memo) *workflowservice.StartWorkflowExecutionRequest {
	return &workflowservice.StartWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowId: id, WorkflowType: &commonpb.WorkflowType{Name: "limit-start-workflow"},
		TaskQueue: &taskqueuepb.TaskQueue{Name: queue}, Input: input, Memo: memo, RequestId: id + "-request",
	}
}

func limitSignalWorkflow(ctx workflow.Context) error {
	workflow.GetSignalChannel(ctx, "go").Receive(ctx, nil)
	return nil
}

func TestSignalBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "limit-signal-workflow", limitSignalWorkflow) })
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "signal-size"}, "limit-signal-workflow")
	ws := e.client.WorkflowService()
	exec := &commonpb.WorkflowExecution{WorkflowId: run.GetID(), RunId: run.GetRunID()}

	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: exec, SignalName: "go", Input: oversizedPayloads(t), RequestId: "too-big",
	})
	cancel()
	requireInvalidArgumentMessage(t, "oversized signal", err, "Blob data size exceeds limit.")
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED {
			t.Fatalf("the rejected signal was recorded: %v", ev)
		}
	}

	// Exactly one byte under the error limit is only a warning and is accepted.
	under := payloadsOfSize(t, limitBlobError-1)
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, WorkflowExecution: exec, SignalName: "go", Input: under, RequestId: "just-under",
	})
	cancel()
	if err != nil {
		t.Fatalf("signal one byte under the limit: %v", err)
	}
	waitForCondition(t, "the accepted signal in history", 5*time.Second, func() (bool, error) {
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED {
				return true, nil
			}
		}
		return false, nil
	})
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow after the accepted signal: %v", err)
	}
}

func TestStartBlobSizeLimits(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	ws := e.client.WorkflowService()
	blobMessage, memoMessage := "Blob data size exceeds limit.", "Memo size exceeds limit."

	t.Run("start input", func(t *testing.T) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.StartWorkflowExecution(ctx, limitStartRequest("start-input-size", testTaskQueue, oversizedPayloads(t), nil))
		requireInvalidArgumentMessage(t, "oversized start input", err, blobMessage)
	})
	t.Run("start memo", func(t *testing.T) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.StartWorkflowExecution(ctx, limitStartRequest("start-memo-size", testTaskQueue, nil, oversizedMemo()))
		requireInvalidArgumentMessage(t, "oversized start memo", err, memoMessage)
	})

	newSignalWithStart := func(id string, input, signal *commonpb.Payloads, memo *commonpb.Memo) *workflowservice.SignalWithStartWorkflowExecutionRequest {
		return &workflowservice.SignalWithStartWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: id, WorkflowType: &commonpb.WorkflowType{Name: "limit-start-workflow"},
			TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue}, Input: input, Memo: memo, RequestId: id + "-request",
			SignalName: "go", SignalInput: signal,
		}
	}
	t.Run("signal-with-start input", func(t *testing.T) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.SignalWithStartWorkflowExecution(ctx, newSignalWithStart("sws-input-size", oversizedPayloads(t), nil, nil))
		requireInvalidArgumentMessage(t, "oversized signal-with-start input", err, blobMessage)
	})
	t.Run("signal-with-start memo", func(t *testing.T) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.SignalWithStartWorkflowExecution(ctx, newSignalWithStart("sws-memo-size", nil, nil, oversizedMemo()))
		requireInvalidArgumentMessage(t, "oversized signal-with-start memo", err, memoMessage)
	})
	t.Run("signal-with-start signal input", func(t *testing.T) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.SignalWithStartWorkflowExecution(ctx, newSignalWithStart("sws-signal-size", nil, oversizedPayloads(t), nil))
		requireInvalidArgumentMessage(t, "oversized signal-with-start signal input", err, blobMessage)
	})
}

func TestMultiOperationStartBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	requestFor := func(id string, input *commonpb.Payloads, memo *commonpb.Memo) *workflowservice.ExecuteMultiOperationRequest {
		start := limitStartRequest(id, testTaskQueue, input, memo)
		return &workflowservice.ExecuteMultiOperationRequest{
			Namespace: temporalcompat.Namespace,
			Operations: []*workflowservice.ExecuteMultiOperationRequest_Operation{
				{Operation: &workflowservice.ExecuteMultiOperationRequest_Operation_StartWorkflow{StartWorkflow: start}},
				{Operation: &workflowservice.ExecuteMultiOperationRequest_Operation_UpdateWorkflow{UpdateWorkflow: &workflowservice.UpdateWorkflowExecutionRequest{
					Namespace: temporalcompat.Namespace, WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: start.GetWorkflowId()},
					WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED},
					Request:    &updatepb.Request{Meta: &updatepb.Meta{UpdateId: "update-size"}, Input: &updatepb.Input{Name: "update"}},
				}}},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		input   *commonpb.Payloads
		memo    *commonpb.Memo
		message string
	}{
		{name: "input", input: oversizedPayloads(t), message: "Blob data size exceeds limit."},
		{name: "memo", memo: oversizedMemo(), message: "Memo size exceeds limit."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := rpcCtx(5 * time.Second)
			_, err := e.client.WorkflowService().ExecuteMultiOperation(ctx, requestFor("multiop-size-"+tc.name, tc.input, tc.memo))
			cancel()
			ops := opErrors(t, err)
			requireInvalidArgumentMessage(t, "oversized multi-operation start "+tc.name, ops[0], tc.message)
			if !isOpAborted(ops[1]) {
				t.Fatalf("update operation error = %v, want aborted", ops[1])
			}
		})
	}
}

// limitActivityWorkflow schedules an activity on the idle queue. Tests poll
// and answer that activity through the raw service, so the SDK worker's own
// payload checks do not run.
func limitActivityWorkflow(ctx workflow.Context) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ActivityID: "limit-activity", TaskQueue: idleTaskQueue, StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Millisecond, MaximumAttempts: 3},
	})
	return workflow.ExecuteActivity(ctx, "limit-activity").Get(ctx, nil)
}

func registerLimitActivityWorkflow(reg worker.Registry) {
	registerWorkflow(reg, "limit-activity-workflow", limitActivityWorkflow)
}

func pollActivityTask(t *testing.T, e *env) *workflowservice.PollActivityTaskQueueResponse {
	t.Helper()
	ctx, cancel := rpcCtx(8 * time.Second)
	defer cancel()
	task, err := e.client.WorkflowService().PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: "limit-test",
	})
	if err != nil {
		t.Fatalf("poll activity task: %v", err)
	}
	if len(task.GetTaskToken()) == 0 {
		t.Fatal("poll activity task returned no task")
	}
	return task
}

func startAndPollActivity(t *testing.T, e *env, id string) (client.WorkflowRun, *workflowservice.PollActivityTaskQueueResponse) {
	t.Helper()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, "limit-activity-workflow")
	return run, pollActivityTask(t, e)
}

func waitActivityFailure(t *testing.T, e *env, run client.WorkflowRun) *historypb.ActivityTaskFailedEventAttributes {
	t.Helper()
	var attrs *historypb.ActivityTaskFailedEventAttributes
	waitForCondition(t, "activity failure", 10*time.Second, func() (bool, error) {
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if attrs = ev.GetActivityTaskFailedEventAttributes(); attrs != nil {
				return true, nil
			}
		}
		return false, nil
	})
	return attrs
}

func requireActivityServerFailure(t *testing.T, attrs *historypb.ActivityTaskFailedEventAttributes, message string) {
	t.Helper()
	failure := attrs.GetFailure()
	if failure.GetMessage() != message {
		t.Fatalf("activity failure message = %q, want %q", failure.GetMessage(), message)
	}
	if info := failure.GetServerFailureInfo(); info == nil || !info.GetNonRetryable() {
		t.Fatalf("activity server failure info = %+v, want non-retryable", info)
	}
	if failure.GetSource() != "" {
		t.Fatalf("server failure source = %q, want empty", failure.GetSource())
	}
	if attrs.GetRetryState() != enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE {
		t.Fatalf("retry state = %s, want NON_RETRYABLE_FAILURE", attrs.GetRetryState())
	}
}

func requireWorkflowSeesServerError(t *testing.T, run client.WorkflowRun, message string) {
	t.Helper()
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var serverErr *temporal.ServerError
	if !errors.As(err, &serverErr) {
		t.Fatalf("workflow error %T (%v) does not contain ServerError", err, err)
	}
	if serverErr.Message() != message {
		t.Fatalf("server error message = %q, want %q", serverErr.Message(), message)
	}
}

func TestActivityCompletedBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, registerLimitActivityWorkflow)
	ws := e.client.WorkflowService()

	for _, byID := range []bool{false, true} {
		name, suffix := "token", "token"
		if byID {
			name, suffix = "id", "id"
		}
		t.Run(name, func(t *testing.T) {
			run, task := startAndPollActivity(t, e, "complete-size-"+suffix)
			ctx, cancel := rpcCtx(5 * time.Second)
			var err error
			if byID {
				_, err = ws.RespondActivityTaskCompletedById(ctx, &workflowservice.RespondActivityTaskCompletedByIdRequest{
					Namespace: temporalcompat.Namespace, WorkflowId: run.GetID(), RunId: run.GetRunID(), ActivityId: task.GetActivityId(),
					Result: oversizedPayloads(t), Identity: "limit-test",
				})
			} else {
				_, err = ws.RespondActivityTaskCompleted(ctx, &workflowservice.RespondActivityTaskCompletedRequest{
					TaskToken: task.GetTaskToken(), Result: oversizedPayloads(t), Identity: "limit-test",
				})
			}
			cancel()
			if err != nil {
				t.Fatalf("oversized completion: %v", err)
			}
			attrs := waitActivityFailure(t, e, run)
			requireActivityServerFailure(t, attrs, "Complete result exceeds size limit.")
			requireWorkflowSeesServerError(t, run, "Complete result exceeds size limit.")
		})
	}
}

func TestActivityHeartbeatBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, registerLimitActivityWorkflow)
	ws := e.client.WorkflowService()
	for _, byID := range []bool{false, true} {
		name, suffix := "token", "token"
		if byID {
			name, suffix = "id", "id"
		}
		t.Run(name, func(t *testing.T) {
			run, task := startAndPollActivity(t, e, "heartbeat-size-"+suffix)
			ctx, cancel := rpcCtx(5 * time.Second)
			var err error
			cancelRequested := false
			if byID {
				var resp *workflowservice.RecordActivityTaskHeartbeatByIdResponse
				resp, err = ws.RecordActivityTaskHeartbeatById(ctx, &workflowservice.RecordActivityTaskHeartbeatByIdRequest{
					Namespace: temporalcompat.Namespace, WorkflowId: run.GetID(), RunId: run.GetRunID(), ActivityId: task.GetActivityId(),
					Details: oversizedPayloads(t), Identity: "limit-test",
				})
				cancelRequested = resp.GetCancelRequested()
			} else {
				var resp *workflowservice.RecordActivityTaskHeartbeatResponse
				resp, err = ws.RecordActivityTaskHeartbeat(ctx, &workflowservice.RecordActivityTaskHeartbeatRequest{
					TaskToken: task.GetTaskToken(), Details: oversizedPayloads(t), Identity: "limit-test",
				})
				cancelRequested = resp.GetCancelRequested()
			}
			cancel()
			if err != nil {
				t.Fatalf("oversized heartbeat: %v", err)
			}
			if !cancelRequested {
				t.Fatal("oversized heartbeat did not answer CancelRequested")
			}
			attrs := waitActivityFailure(t, e, run)
			requireActivityServerFailure(t, attrs, "Heartbeat details exceed size limit.")
		})
	}
}

func oversizedApplicationFailure() *failurepb.Failure {
	return &failurepb.Failure{
		Message:    strings.Repeat("failure", 500),
		StackTrace: strings.Repeat("stack", 200),
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type: "OversizedFailure",
		}},
	}
}

func requireReplacementFailure(t *testing.T, failure *failurepb.Failure) {
	t.Helper()
	if failure.GetMessage() != "Failure exceeds size limit." {
		t.Fatalf("replacement message = %q, want %q", failure.GetMessage(), "Failure exceeds size limit.")
	}
	if info := failure.GetServerFailureInfo(); info == nil || !info.GetNonRetryable() {
		t.Fatalf("replacement server info = %+v, want non-retryable", info)
	}
	if failure.GetSource() != "" {
		t.Fatalf("replacement source = %q, want empty", failure.GetSource())
	}
	cause := failure.GetCause()
	if cause == nil {
		t.Fatal("replacement has no truncated cause")
	}
	if app := cause.GetApplicationFailureInfo(); app == nil || app.GetType() != "OversizedFailure" {
		t.Fatalf("truncated cause application info = %+v", app)
	}
	if len(cause.GetMessage()) == 0 || len(cause.GetMessage()) >= len(strings.Repeat("failure", 500)) {
		t.Fatalf("truncated cause message length = %d", len(cause.GetMessage()))
	}
}

func TestActivityFailedBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, registerLimitActivityWorkflow)
	ws := e.client.WorkflowService()

	t.Run("oversized failure by token", func(t *testing.T) {
		run, task := startAndPollActivity(t, e, "failed-size-token")
		ctx, cancel := rpcCtx(5 * time.Second)
		resp, err := ws.RespondActivityTaskFailed(ctx, &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: task.GetTaskToken(), Failure: oversizedApplicationFailure(), Identity: "limit-test",
		})
		cancel()
		if err != nil {
			t.Fatalf("oversized activity failure: %v", err)
		}
		if len(resp.GetFailures()) != 1 {
			t.Fatalf("response failures = %d, want 1", len(resp.GetFailures()))
		}
		requireReplacementFailure(t, resp.GetFailures()[0])
		attrs := waitActivityFailure(t, e, run)
		requireReplacementFailure(t, attrs.GetFailure())
	})

	t.Run("oversized failure by ID", func(t *testing.T) {
		run, task := startAndPollActivity(t, e, "failed-size-id")
		ctx, cancel := rpcCtx(5 * time.Second)
		resp, err := ws.RespondActivityTaskFailedById(ctx, &workflowservice.RespondActivityTaskFailedByIdRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: run.GetID(), RunId: run.GetRunID(), ActivityId: task.GetActivityId(),
			Failure: oversizedApplicationFailure(), Identity: "limit-test",
		})
		cancel()
		if err != nil {
			t.Fatalf("oversized activity failure by ID: %v", err)
		}
		if len(resp.GetFailures()) != 1 {
			t.Fatalf("response failures = %d, want 1", len(resp.GetFailures()))
		}
		requireReplacementFailure(t, resp.GetFailures()[0])
		attrs := waitActivityFailure(t, e, run)
		requireReplacementFailure(t, attrs.GetFailure())
	})

	t.Run("oversized last heartbeat details", func(t *testing.T) {
		run, task := startAndPollActivity(t, e, "failed-heartbeat-details-size")
		small := &failurepb.Failure{Message: "small", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "Small"}}}
		ctx, cancel := rpcCtx(5 * time.Second)
		resp, err := ws.RespondActivityTaskFailed(ctx, &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: task.GetTaskToken(), Failure: small, LastHeartbeatDetails: oversizedPayloads(t), Identity: "limit-test",
		})
		cancel()
		if err != nil {
			t.Fatalf("activity failure with oversized heartbeat details: %v", err)
		}
		if len(resp.GetFailures()) != 1 {
			t.Fatalf("response failures = %d, want 1", len(resp.GetFailures()))
		}
		reported := resp.GetFailures()[0]
		if reported.GetMessage() != "Heartbeat details exceed size limit." || !reported.GetServerFailureInfo().GetNonRetryable() {
			t.Fatalf("reported heartbeat failure = %+v", reported)
		}

		// The oversized details were dropped rather than sent to history, so
		// the retry carries no heartbeat details.
		retry := pollActivityTask(t, e)
		if size := proto.Size(retry.GetHeartbeatDetails()); size != 0 {
			t.Fatalf("retry heartbeat details proto size = %d, want 0", size)
		}
		final := &failurepb.Failure{Message: "small-final", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "Small", NonRetryable: true}}}
		ctx, cancel = rpcCtx(5 * time.Second)
		_, err = ws.RespondActivityTaskFailed(ctx, &workflowservice.RespondActivityTaskFailedRequest{
			TaskToken: retry.GetTaskToken(), Failure: final, Identity: "limit-test",
		})
		cancel()
		if err != nil {
			t.Fatalf("final activity failure: %v", err)
		}
		attrs := waitActivityFailure(t, e, run)
		if attrs.GetFailure().GetMessage() != "small-final" {
			t.Fatalf("recorded failure message = %q, want the small final failure", attrs.GetFailure().GetMessage())
		}
	})
}

func TestActivityCanceledBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, registerLimitActivityWorkflow)
	ws := e.client.WorkflowService()
	for _, byID := range []bool{false, true} {
		name, suffix := "token", "token"
		if byID {
			name, suffix = "id", "id"
		}
		t.Run(name, func(t *testing.T) {
			run, task := startAndPollActivity(t, e, "cancel-size-"+suffix)
			ctx, cancel := rpcCtx(5 * time.Second)
			var err error
			if byID {
				_, err = ws.RespondActivityTaskCanceledById(ctx, &workflowservice.RespondActivityTaskCanceledByIdRequest{
					Namespace: temporalcompat.Namespace, WorkflowId: run.GetID(), RunId: run.GetRunID(), ActivityId: task.GetActivityId(),
					Details: oversizedPayloads(t), Identity: "limit-test",
				})
			} else {
				_, err = ws.RespondActivityTaskCanceled(ctx, &workflowservice.RespondActivityTaskCanceledRequest{
					TaskToken: task.GetTaskToken(), Details: oversizedPayloads(t), Identity: "limit-test",
				})
			}
			cancel()
			if err != nil {
				t.Fatalf("oversized cancellation: %v", err)
			}
			attrs := waitActivityFailure(t, e, run)
			requireActivityServerFailure(t, attrs, "Cancel details exceed size limit.")
		})
	}
}

func pollWorkflowTask(t *testing.T, e *env, queue string) *workflowservice.PollWorkflowTaskQueueResponse {
	t.Helper()
	ctx, cancel := rpcCtx(8 * time.Second)
	defer cancel()
	task, err := e.client.WorkflowService().PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: queue}, Identity: "limit-test",
	})
	if err != nil {
		t.Fatalf("poll workflow task on %q: %v", queue, err)
	}
	if len(task.GetTaskToken()) == 0 {
		t.Fatalf("poll workflow task on %q returned no task", queue)
	}
	return task
}

func TestWorkflowTaskFailedBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "workflow-task-failed-size", TaskQueue: idleTaskQueue}, "unrun-workflow")
	task := pollWorkflowTask(t, e, idleTaskQueue)
	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := e.client.WorkflowService().RespondWorkflowTaskFailed(ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		TaskToken: task.GetTaskToken(), Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		Failure: oversizedApplicationFailure(), Identity: "limit-test",
	})
	cancel()
	if err != nil {
		t.Fatalf("oversized workflow task failure: %v", err)
	}
	var attrs *historypb.WorkflowTaskFailedEventAttributes
	waitForCondition(t, "workflow task failure", 5*time.Second, func() (bool, error) {
		for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
			if attrs = ev.GetWorkflowTaskFailedEventAttributes(); attrs != nil {
				return true, nil
			}
		}
		return false, nil
	})
	requireReplacementFailure(t, attrs.GetFailure())
}

func TestQueryBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	ws := e.client.WorkflowService()

	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: "missing"},
		Query: &querypb.WorkflowQuery{QueryType: "q", QueryArgs: oversizedPayloads(t)},
	})
	cancel()
	requireInvalidArgumentMessage(t, "oversized query args", err, "Blob data size exceeds limit.")

	// Complete the first workflow task manually, then answer the query task
	// manually with an oversized result.
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "query-result-size", TaskQueue: idleTaskQueue}, "unrun-workflow")
	first := pollWorkflowTask(t, e, idleTaskQueue)
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		TaskToken: first.GetTaskToken(), Identity: "limit-test",
	})
	cancel()
	if err != nil {
		t.Fatalf("complete first workflow task: %v", err)
	}

	queryErr := make(chan error, 1)
	go func() {
		ctx, cancel := rpcCtx(10 * time.Second)
		defer cancel()
		_, err := ws.QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{
			Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: run.GetID(), RunId: run.GetRunID()},
			Query: &querypb.WorkflowQuery{QueryType: "q"},
		})
		queryErr <- err
	}()
	queryTask := pollWorkflowTask(t, e, idleTaskQueue)
	if queryTask.GetQuery() == nil {
		t.Fatal("polled workflow task is not a query task")
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.RespondQueryTaskCompleted(ctx, &workflowservice.RespondQueryTaskCompletedRequest{
		TaskToken: queryTask.GetTaskToken(), CompletedType: enumspb.QUERY_RESULT_TYPE_ANSWERED, QueryResult: oversizedPayloads(t),
	})
	cancel()
	if err != nil {
		t.Fatalf("oversized query result response: %v", err)
	}
	err = <-queryErr
	var failed *serviceerror.QueryFailed
	if !errors.As(asServiceError(err), &failed) || !strings.Contains(err.Error(), "Blob data size exceeds limit.") {
		t.Fatalf("query error = %v (%T), want QueryFailed with the size message", err, err)
	}
}

func limitSchedule(id string, input *commonpb.Payloads) *schedulepb.Schedule {
	return &schedulepb.Schedule{
		Spec: &schedulepb.ScheduleSpec{
			Interval:  []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
			StartTime: timestamppb.New(time.Now().Add(24 * time.Hour)),
		},
		Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
			WorkflowId: id, WorkflowType: &commonpb.WorkflowType{Name: "limit-start-workflow"}, TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue}, Input: input,
		}}},
		State: &schedulepb.ScheduleState{Paused: true},
	}
}

func TestScheduleBlobSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	ws := e.client.WorkflowService()

	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := ws.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "create-schedule-size", RequestId: "create-size",
		Schedule: limitSchedule("create-schedule-wf", oversizedPayloads(t)),
	})
	cancel()
	requireInvalidArgumentMessage(t, "oversized created schedule", err, "Blob data size exceeds limit.")

	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "create-schedule-memo-size", RequestId: "create-memo-size",
		Schedule: limitSchedule("create-schedule-memo-wf", nil), Memo: oversizedMemo(),
	})
	cancel()
	requireInvalidArgumentMessage(t, "oversized create-schedule memo", err, "Memo size exceeds limit.")

	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "update-schedule-size", RequestId: "create-for-update",
		Schedule: limitSchedule("update-schedule-wf", nil),
	})
	cancel()
	if err != nil {
		t.Fatalf("create schedule for update: %v", err)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = ws.UpdateSchedule(ctx, &workflowservice.UpdateScheduleRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "update-schedule-size", RequestId: "update-size",
		Schedule: limitSchedule("update-schedule-wf", oversizedPayloads(t)),
	})
	cancel()
	requireInvalidArgumentMessage(t, "oversized updated schedule", err, "Blob data size exceeds limit.")
}

func TestNamespaceBlobSizeLimits(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, nil)
	ctx, cancel := rpcCtx(5 * time.Second)
	resp, err := e.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: temporalcompat.Namespace})
	cancel()
	if err != nil {
		t.Fatalf("describe namespace: %v", err)
	}
	limits := resp.GetNamespaceInfo().GetLimits()
	if limits.GetBlobSizeLimitError() != limitBlobError || limits.GetMemoSizeLimitError() != limitMemoError {
		t.Fatalf("namespace limits = %+v, want blob %d and memo %d", limits, limitBlobError, limitMemoError)
	}
}
