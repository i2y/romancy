package temporalcompat_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy/temporalcompat"
)

// failingActivity fails every attempt with a message of size bytes.
func failingActivity(_ context.Context, size int) error {
	return temporal.NewApplicationError(strings.Repeat("x", size), "Big")
}

func failTwiceWorkflow(ctx workflow.Context, size int, interval time.Duration) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: interval, MaximumAttempts: 2},
	})
	return workflow.ExecuteActivity(ctx, failingActivity, size).Get(ctx, nil)
}

// newRetriedFailureEnv keeps retried failures up to 1000 bytes and warns
// from 500.
func newRetriedFailureEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, func(o *temporalcompat.Options) {
		o.MutableStateActivityFailureSizeLimitError = 1000
		o.MutableStateActivityFailureSizeLimitWarn = 500
	}, worker.Options{}, func(r worker.Registry) {
		r.RegisterWorkflow(failTwiceWorkflow)
		r.RegisterActivity(failingActivity)
	})
}

// requireTruncatedFailure checks a failure a Temporal server kept for a
// retried attempt whose failure was over the limit: a retryable server
// failure whose cause is the attempt's failure truncated to the limit.
func requireTruncatedFailure(t *testing.T, what string, f *failurepb.Failure, original string, limit int) {
	t.Helper()
	if f.GetMessage() != "Failure exceeds size limit." || f.GetServerFailureInfo() == nil ||
		f.GetServerFailureInfo().GetNonRetryable() || f.GetSource() != "" {
		t.Fatalf("%s = %s, want a retryable server failure \"Failure exceeds size limit.\"", what, summarizeFailure(f))
	}
	c := f.GetCause()
	if c.GetApplicationFailureInfo().GetType() != "Big" || c.GetApplicationFailureInfo().GetNonRetryable() {
		t.Fatalf("%s: cause = %s, want the application failure of type Big", what, summarizeFailure(c))
	}
	if m := c.GetMessage(); m == "" || len(m) >= len(original) || !strings.HasPrefix(original, m) || proto.Size(c) > limit {
		t.Fatalf("%s: cause message of %d bytes (cause %d bytes), want a prefix of the %d-byte message within %d bytes",
			what, len(m), proto.Size(c), len(original), limit)
	}
}

func TestRetriedActivityFailureOverLimitIsTruncated(t *testing.T) {
	e := newRetriedFailureEnv(t)
	cases := []struct {
		name      string
		size      int
		truncated bool
	}{
		{"over-error-limit", 2000, true},
		{"over-warn-limit", 700, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "retried-failure-" + tc.name}, failTwiceWorkflow, tc.size, 10*time.Millisecond)
			if err := getWorkflowResult(t, run, nil); err == nil {
				t.Fatal("workflow succeeded, want the activity's failure")
			}
			original := strings.Repeat("x", tc.size)
			var started, failed bool
			for _, ev := range collectHistory(t, e.client, run.GetID(), run.GetRunID()) {
				switch ev.GetEventType() {
				case enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
					started = true
					a := ev.GetActivityTaskStartedEventAttributes()
					if a.GetAttempt() != 2 {
						t.Fatalf("started attempt = %d, want 2", a.GetAttempt())
					}
					if tc.truncated {
						requireTruncatedFailure(t, "started event's last failure", a.GetLastFailure(), original, 1000)
					} else if a.GetLastFailure().GetMessage() != original || a.GetLastFailure().GetApplicationFailureInfo().GetType() != "Big" {
						t.Fatalf("started event's last failure = %s, want the attempt's failure as it is", summarizeFailure(a.GetLastFailure()))
					}
				case enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED:
					// The last attempt's failure is not retried: the server
					// records it as the worker reported it.
					failed = true
					if f := ev.GetActivityTaskFailedEventAttributes().GetFailure(); f.GetMessage() != original {
						t.Fatalf("failed event's failure has a %d-byte message, want the %d-byte original", len(f.GetMessage()), tc.size)
					}
				}
			}
			if !started || !failed {
				t.Fatalf("history has started %v, failed %v; want both", started, failed)
			}
		})
	}
}

func TestDescribeReportsTruncatedRetriedFailure(t *testing.T) {
	e := newRetriedFailureEnv(t)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "retried-failure-describe"}, failTwiceWorkflow, 2000, time.Hour)
	var last *failurepb.Failure
	waitForCondition(t, "the activity's retry", 10*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		d, err := e.client.WorkflowService().DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: run.GetID(), RunId: run.GetRunID()},
		})
		if err != nil {
			return false, err
		}
		for _, p := range d.GetPendingActivities() {
			if p.GetAttempt() == 2 {
				last = p.GetLastFailure()
				return true, nil
			}
		}
		return false, nil
	})
	requireTruncatedFailure(t, "pending activity's last failure", last, strings.Repeat("x", 2000), 1000)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, run.GetID(), run.GetRunID(), "done"); err != nil {
		t.Fatalf("terminate: %v", err)
	}
}

// summarizeFailure shows a failure without its long message.
func summarizeFailure(f *failurepb.Failure) string {
	m := f.GetMessage()
	if len(m) > 40 {
		m = fmt.Sprintf("%s... (%d bytes)", m[:40], len(m))
	}
	return fmt.Sprintf("{message %q, source %q, info %v, cause %v}", m, f.GetSource(), f.GetFailureInfo(), f.GetCause() != nil)
}
