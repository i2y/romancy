package temporalcompat_test

import (
	"context"
	"errors"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// TestDescribePendingActivities drives one run by hand on a task queue no
// worker polls, so that each activity stays where the test leaves it, and
// checks DescribeWorkflowExecution's pending activities against a Temporal
// server's (GetPendingActivityInfo): a failed attempt waiting for its
// retry, an attempt that ended the activity (the next workflow task, which
// records the close event, is never polled), a started attempt that
// heartbeated, and an attempt no worker took.
func TestDescribePendingActivities(t *testing.T) {
	t.Parallel()
	const identity = "describe-pending-worker"
	e := newEnv(t, func(worker.Registry) {})
	ws := e.client.WorkflowService()
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "describe-pending", TaskQueue: idleTaskQueue}, "describe-pending-workflow")
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()

	wt, err := ws.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue}, Identity: identity,
	})
	if err != nil {
		t.Fatalf("poll workflow task: %v", err)
	}
	schedule := func(id string) *commandpb.Command {
		return &commandpb.Command{
			CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
			Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
				ActivityId:             id,
				ActivityType:           &commonpb.ActivityType{Name: "describe-pending-activity"},
				TaskQueue:              &taskqueuepb.TaskQueue{Name: "describe-pending-" + id},
				ScheduleToCloseTimeout: durationpb.New(2 * time.Hour),
				StartToCloseTimeout:    durationpb.New(time.Hour),
				RetryPolicy:            &commonpb.RetryPolicy{InitialInterval: durationpb.New(time.Hour), BackoffCoefficient: 2, MaximumAttempts: 3},
			}},
		}
	}
	if _, err := ws.RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: identity,
		Commands: []*commandpb.Command{schedule("retrying"), schedule("ended"), schedule("running"), schedule("queued")},
	}); err != nil {
		t.Fatalf("schedule the activities: %v", err)
	}
	poll := func(id string) *workflowservice.PollActivityTaskQueueResponse {
		t.Helper()
		at, err := ws.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
			Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: "describe-pending-" + id}, Identity: identity,
		})
		if err != nil {
			t.Fatalf("poll activity %s: %v", id, err)
		}
		if at.GetActivityId() != id {
			t.Fatalf("polled activity %q, want %q", at.GetActivityId(), id)
		}
		return at
	}
	fail := func(id string, f *failurepb.Failure) {
		t.Helper()
		if _, err := ws.RespondActivityTaskFailed(ctx, &workflowservice.RespondActivityTaskFailedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: poll(id).GetTaskToken(), Identity: identity, Failure: f,
		}); err != nil {
			t.Fatalf("fail activity %s: %v", id, err)
		}
	}
	applicationFailure := func(message, typ string, nonRetryable bool) *failurepb.Failure {
		return &failurepb.Failure{Message: message, FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: typ, NonRetryable: nonRetryable},
		}}
	}
	fail("retrying", applicationFailure("try again", "Flaky", false))
	fail("ended", applicationFailure("give up", "Fatal", true))
	dc := converter.GetDefaultDataConverter()
	details, err := dc.ToPayloads("progress-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.RecordActivityTaskHeartbeat(ctx, &workflowservice.RecordActivityTaskHeartbeatRequest{
		Namespace: temporalcompat.Namespace, TaskToken: poll("running").GetTaskToken(), Details: details, Identity: identity,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	scheduledAt := map[string]time.Time{}
	for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
		if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil {
			scheduledAt[a.GetActivityId()] = ev.GetEventTime().AsTime()
		}
	}
	desc, err := ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: run.GetID(), RunId: run.GetRunID()},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	pending := map[string]*workflowpb.PendingActivityInfo{}
	for _, p := range desc.GetPendingActivities() {
		pending[p.GetActivityId()] = p
	}
	if len(pending) != 3 || pending["retrying"] == nil || pending["running"] == nil || pending["queued"] == nil {
		t.Fatalf("pending activities = %v, want retrying, running and queued", desc.GetPendingActivities())
	}

	r := pending["retrying"]
	if r.GetState() != enumspb.PENDING_ACTIVITY_STATE_SCHEDULED || r.GetAttempt() != 2 {
		t.Fatalf("retrying: state %s, attempt %d, want SCHEDULED, 2", r.GetState(), r.GetAttempt())
	}
	if r.GetLastFailure().GetMessage() != "try again" || r.GetLastFailure().GetApplicationFailureInfo().GetType() != "Flaky" {
		t.Fatalf("retrying: last failure = %v", r.GetLastFailure())
	}
	if r.GetLastAttemptCompleteTime() == nil {
		t.Fatal("retrying: no last attempt complete time")
	}
	retryAt := r.GetLastAttemptCompleteTime().AsTime().Add(time.Hour)
	if !r.GetNextAttemptScheduleTime().AsTime().Equal(retryAt) || !r.GetScheduledTime().AsTime().Equal(retryAt) {
		t.Fatalf("retrying: next attempt %v, scheduled %v, want %v", r.GetNextAttemptScheduleTime().AsTime(), r.GetScheduledTime().AsTime(), retryAt)
	}
	if got := r.GetCurrentRetryInterval().AsDuration(); got != time.Hour {
		t.Fatalf("retrying: current retry interval = %v, want 1h", got)
	}
	if r.GetLastWorkerIdentity() != identity || r.GetLastStartedTime() != nil || r.GetLastHeartbeatTime() != nil {
		t.Fatalf("retrying: identity %q, started %v, heartbeat %v", r.GetLastWorkerIdentity(), r.GetLastStartedTime(), r.GetLastHeartbeatTime())
	}
	if want := scheduledAt["retrying"].Add(2 * time.Hour); r.GetMaximumAttempts() != 3 || !r.GetExpirationTime().AsTime().Equal(want) {
		t.Fatalf("retrying: maximum attempts %d, expiration %v, want 3, %v", r.GetMaximumAttempts(), r.GetExpirationTime().AsTime(), want)
	}
	if o := r.GetActivityOptions(); o.GetTaskQueue().GetName() != "describe-pending-retrying" ||
		o.GetRetryPolicy().GetInitialInterval().AsDuration() != time.Hour || o.GetStartToCloseTimeout().AsDuration() != time.Hour {
		t.Fatalf("retrying: activity options = %v", o)
	}

	s := pending["running"]
	if s.GetState() != enumspb.PENDING_ACTIVITY_STATE_STARTED || s.GetAttempt() != 1 || s.GetLastStartedTime() == nil || s.GetLastWorkerIdentity() != identity {
		t.Fatalf("running: state %s, attempt %d, started %v, identity %q", s.GetState(), s.GetAttempt(), s.GetLastStartedTime(), s.GetLastWorkerIdentity())
	}
	var got string
	if s.GetLastHeartbeatTime() == nil || dc.FromPayloads(s.GetHeartbeatDetails(), &got) != nil || got != "progress-1" {
		t.Fatalf("running: heartbeat %v with details %v, want progress-1", s.GetLastHeartbeatTime(), s.GetHeartbeatDetails())
	}
	if s.GetCurrentRetryInterval() != nil || s.GetNextAttemptScheduleTime() != nil || s.GetLastFailure() != nil {
		t.Fatalf("running: retry interval %v, next attempt %v, last failure %v", s.GetCurrentRetryInterval(), s.GetNextAttemptScheduleTime(), s.GetLastFailure())
	}

	q := pending["queued"]
	if q.GetState() != enumspb.PENDING_ACTIVITY_STATE_SCHEDULED || q.GetAttempt() != 1 || !q.GetScheduledTime().AsTime().Equal(scheduledAt["queued"]) {
		t.Fatalf("queued: state %s, attempt %d, scheduled %v", q.GetState(), q.GetAttempt(), q.GetScheduledTime().AsTime())
	}
	// A server reports the backoff interval of the attempt, without waiting.
	if q.GetCurrentRetryInterval().AsDuration() != time.Hour || q.GetNextAttemptScheduleTime() != nil || q.GetLastWorkerIdentity() != "" {
		t.Fatalf("queued: retry interval %v, next attempt %v, identity %q", q.GetCurrentRetryInterval(), q.GetNextAttemptScheduleTime(), q.GetLastWorkerIdentity())
	}
}

// TestActivityScheduleToCloseTimeoutRetryState checks an activity whose
// ScheduleToClose timeout fires while its attempt runs. A Temporal server
// does not retry that timeout, and reports the retry state
// NON_RETRYABLE_FAILURE, not TIMEOUT (the server's functional test
// TestActivityScheduleToClose_FiredDuringActivityRun).
func TestActivityScheduleToCloseTimeoutRetryState(t *testing.T) {
	t.Parallel()
	const wfName = "activity-schedule-to-close-workflow"
	const actName = "schedule-to-close-activity"

	blocked := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	wf := func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			ScheduleToCloseTimeout: 500 * time.Millisecond,
			StartToCloseTimeout:    10 * time.Second,
		})
		return workflow.ExecuteActivity(ctx, actName).Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, blocked)
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-schedule-to-close"}, wfName)
	err := getWorkflowResult(t, run, nil)
	var activityErr *temporal.ActivityError
	if !errors.As(err, &activityErr) {
		t.Fatalf("error %T (%v) does not contain ActivityError", err, err)
	}
	if got := activityErr.RetryState(); got != enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE {
		t.Fatalf("retry state = %s, want NON_RETRYABLE_FAILURE", got)
	}
	var timeoutErr *temporal.TimeoutError
	if !errors.As(err, &timeoutErr) || timeoutErr.TimeoutType() != enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE {
		t.Fatalf("error %v, want a SCHEDULE_TO_CLOSE timeout", err)
	}
}
