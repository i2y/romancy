package temporalcompat_test

import (
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// TestDescribeShowsAnAttemptThatEndedAsItIsRecorded: a Temporal server ends
// an attempt and changes the activity's info in one write, so Describe
// never shows the activity without the heartbeat of an attempt that timed
// out. Here the run records the end after the attempt left the lookups:
// Describe in between shows the attempt as ended.
func TestDescribeShowsAnAttemptThatEndedAsItIsRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	ending, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	temporalcompat.SetBeforeAttemptRecorded(e.frontend, func(_ string, attempt int32) {
		if attempt == 1 {
			close(ending)
			<-release
		}
	})
	const wfID = "describe-ended-attempt"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "ended-attempt-workflow")
	cmd := scheduleActivityCommand("a", nil)
	attrs := cmd.GetScheduleActivityTaskCommandAttributes()
	attrs.StartToCloseTimeout = durationpb.New(time.Second)
	attrs.RetryPolicy = &commonpb.RetryPolicy{InitialInterval: durationpb.New(time.Hour)}
	if err := h.complete(h.poll(1), cmd); err != nil {
		t.Fatalf("schedule the activity: %v", err)
	}
	at := h.pollActivity(1)
	details := &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte("7771")}}}
	if _, err := h.ws.RecordActivityTaskHeartbeat(h.ctx, &workflowservice.RecordActivityTaskHeartbeatRequest{
		Namespace: temporalcompat.Namespace, TaskToken: at.GetTaskToken(), Details: details, Identity: handIdentity,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	select {
	case <-ending:
	case <-time.After(10 * time.Second):
		t.Fatal("the attempt did not time out")
	}
	d, err := h.ws.DescribeWorkflowExecution(h.ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: wfID, RunId: run.GetRunID()},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if len(d.GetPendingActivities()) != 1 {
		t.Fatalf("pending activities %v, want one", d.GetPendingActivities())
	}
	p := d.GetPendingActivities()[0]
	if !proto.Equal(p.GetHeartbeatDetails(), details) {
		t.Errorf("heartbeat details %v, want %v", p.GetHeartbeatDetails(), details)
	}
	if p.GetAttempt() != 2 || p.GetState() != enumspb.PENDING_ACTIVITY_STATE_SCHEDULED {
		t.Errorf("attempt %d %v, want attempt 2 scheduled", p.GetAttempt(), p.GetState())
	}
	if p.GetLastFailure().GetTimeoutFailureInfo() == nil {
		t.Errorf("last failure %v, want the attempt's timeout", p.GetLastFailure())
	}
}
