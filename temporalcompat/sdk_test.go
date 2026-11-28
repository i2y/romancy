package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

func TestActivityResult(t *testing.T) {
	t.Parallel()
	const wfName = "activity-result-workflow"
	const actName = "echo-activity"

	echo := func(_ context.Context, in string) (string, error) {
		return "echo:" + in, nil
	}
	wf := func(ctx workflow.Context, in string) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 2 * time.Second})
		var out string
		if err := workflow.ExecuteActivity(ctx, actName, in).Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, echo)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-result"}, wfName, "hello")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "echo:hello" {
		t.Fatalf("result = %q, want %q", out, "echo:hello")
	}
}

func TestActivityRetryThenSuccess(t *testing.T) {
	t.Parallel()
	const wfName = "activity-retry-workflow"
	const actName = "flaky-activity"

	var calls atomic.Int32
	flaky := func(_ context.Context) (string, error) {
		n := calls.Add(1)
		if n < 3 {
			return "", fmt.Errorf("attempt %d failed", n)
		}
		return "ok", nil
	}
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 2 * time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts:    3,
				InitialInterval:    100 * time.Millisecond,
				BackoffCoefficient: 1,
			},
		})
		var out string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, flaky)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-retry"}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "ok" {
		t.Fatalf("result = %q, want ok", out)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("activity calls = %d, want 3", got)
	}
}

func TestActivityNonRetryableApplicationError(t *testing.T) {
	t.Parallel()
	const wfName = "activity-application-error-workflow"
	const actName = "non-retryable-activity"

	var calls atomic.Int32
	failing := func(_ context.Context) error {
		calls.Add(1)
		return temporal.NewNonRetryableApplicationError("bad input", "BadInput", nil, "detail-1", 42)
	}
	wf := func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 2 * time.Second,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5, InitialInterval: 100 * time.Millisecond},
		})
		return workflow.ExecuteActivity(ctx, actName).Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, failing)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-application-error"}, wfName)
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var activityErr *temporal.ActivityError
	if !errors.As(err, &activityErr) {
		t.Fatalf("error %T (%v) does not contain ActivityError", err, err)
	}
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) {
		t.Fatalf("error %T (%v) does not contain ApplicationError", err, err)
	}
	if applicationErr.Type() != "BadInput" {
		t.Fatalf("application error type = %q, want BadInput", applicationErr.Type())
	}
	var detail string
	var number int
	if err := applicationErr.Details(&detail, &number); err != nil {
		t.Fatalf("decode application error details: %v", err)
	}
	if detail != "detail-1" || number != 42 {
		t.Fatalf("details = (%q, %d), want (detail-1, 42)", detail, number)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("activity calls = %d, want 1 for a non-retryable error", got)
	}
	if got := describeWorkflow(t, e.client, "activity-application-error", run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_FAILED {
		t.Fatalf("status = %s, want FAILED", got)
	}
}

func TestActivityStartToCloseTimeout(t *testing.T) {
	t.Parallel()
	const wfName = "activity-start-to-close-workflow"
	const actName = "slow-activity"

	slow := func(_ context.Context) error {
		time.Sleep(1200 * time.Millisecond)
		return nil
	}
	wf := func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 300 * time.Millisecond,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		})
		return workflow.ExecuteActivity(ctx, actName).Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, slow)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-start-to-close"}, wfName)
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var timeoutErr *temporal.TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("error %T (%v) does not contain TimeoutError", err, err)
	}
	if got := timeoutErr.TimeoutType(); got != enumspb.TIMEOUT_TYPE_START_TO_CLOSE {
		t.Fatalf("timeout type = %s, want START_TO_CLOSE", got)
	}
}

func TestActivityHeartbeatTimeoutAndDetails(t *testing.T) {
	t.Parallel()
	const wfName = "activity-heartbeat-workflow"
	const actName = "heartbeat-activity"

	heartbeat := func(ctx context.Context) (string, error) {
		info := activity.GetInfo(ctx)
		if info.Attempt == 1 {
			activity.RecordHeartbeat(ctx, "progress-1")
			time.Sleep(2200 * time.Millisecond)
			return "", errors.New("first attempt should have timed out")
		}
		var details string
		if err := activity.GetHeartbeatDetails(ctx, &details); err != nil {
			return "", fmt.Errorf("get heartbeat details: %w", err)
		}
		return "resumed:" + details, nil
	}
	wf := func(ctx workflow.Context, maximumAttempts int32) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 3 * time.Second,
			HeartbeatTimeout:    time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts:    maximumAttempts,
				InitialInterval:    100 * time.Millisecond,
				BackoffCoefficient: 1,
			},
		})
		var out string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, heartbeat)
	})

	timeoutRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-heartbeat-timeout"}, wfName, 1)
	detailsRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "activity-heartbeat-details"}, wfName, 2)

	err := getWorkflowResult(t, timeoutRun, nil)
	if err == nil {
		t.Fatal("workflow with one heartbeating attempt unexpectedly succeeded")
	}
	var timeoutErr *temporal.TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("error %T (%v) does not contain TimeoutError", err, err)
	}
	if got := timeoutErr.TimeoutType(); got != enumspb.TIMEOUT_TYPE_HEARTBEAT {
		t.Fatalf("timeout type = %s, want HEARTBEAT", got)
	}

	var out string
	if err := getWorkflowResult(t, detailsRun, &out); err != nil {
		t.Fatalf("details workflow result: %v", err)
	}
	if out != "resumed:progress-1" {
		t.Fatalf("result = %q, want resumed:progress-1", out)
	}
}

func TestWorkflowCancelsActivity(t *testing.T) {
	t.Parallel()
	const wfName = "cancel-activity-workflow"
	const actName = "cancellable-activity"

	started := make(chan struct{}, 1)
	sawCancel := make(chan struct{}, 1)
	cancellable := func(ctx context.Context) error {
		started <- struct{}{}
		for {
			activity.RecordHeartbeat(ctx, "beat")
			select {
			case <-ctx.Done():
				sawCancel <- struct{}{}
				return temporal.NewCanceledError("saw cancellation")
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	wf := func(ctx workflow.Context) (string, error) {
		activityCtx, cancelActivity := workflow.WithCancel(ctx)
		activityCtx = workflow.WithActivityOptions(activityCtx, workflow.ActivityOptions{
			StartToCloseTimeout: 3 * time.Second,
			HeartbeatTimeout:    2 * time.Second,
			WaitForCancellation: true,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		})
		future := workflow.ExecuteActivity(activityCtx, actName)
		cancelNow := workflow.GetSignalChannel(ctx, "cancel-now")
		var ignored string
		cancelNow.Receive(ctx, &ignored)
		cancelActivity()
		var out string
		err := future.Get(ctx, &out)
		if err == nil {
			return "", errors.New("activity unexpectedly succeeded")
		}
		var canceledErr *temporal.CanceledError
		if !errors.As(err, &canceledErr) {
			return "", fmt.Errorf("activity error %T (%v) does not contain CanceledError", err, err)
		}
		return "activity-canceled", nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, cancellable)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "cancel-activity"}, wfName)
	receiveWithTimeout(t, started, "activity to start")
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "cancel-now", "go"); err != nil {
		cancel()
		t.Fatalf("signal workflow: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "activity-canceled" {
		t.Fatalf("result = %q, want activity-canceled", out)
	}
	receiveWithTimeout(t, sawCancel, "activity to observe cancellation")
}

func TestSleepNowAndCancelTimer(t *testing.T) {
	t.Parallel()
	const wfName = "timer-workflow"

	wf := func(ctx workflow.Context) (int64, error) {
		start := workflow.Now(ctx)
		if err := workflow.Sleep(ctx, time.Second); err != nil {
			return 0, err
		}
		elapsed := workflow.Now(ctx).Sub(start)
		if elapsed < 850*time.Millisecond {
			return 0, fmt.Errorf("workflow.Now advanced by only %s", elapsed)
		}
		timerCtx, cancelTimer := workflow.WithCancel(ctx)
		_ = workflow.NewTimer(timerCtx, 3*time.Second)
		cancelTimer()
		return elapsed.Milliseconds(), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "timers"}, wfName)
	var elapsed int64
	if err := getWorkflowResult(t, run, &elapsed); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if elapsed < 850 {
		t.Fatalf("elapsed = %dms, want at least 850ms", elapsed)
	}
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	var startedTimer bool
	canceledTimerIDs := map[string]bool{}
	for _, ev := range events {
		switch ev.EventType {
		case enumspb.EVENT_TYPE_TIMER_STARTED:
			startedTimer = true
		case enumspb.EVENT_TYPE_TIMER_CANCELED:
			canceledTimerIDs[ev.GetTimerCanceledEventAttributes().GetTimerId()] = true
		}
	}
	if !startedTimer || len(canceledTimerIDs) == 0 {
		t.Fatalf("history missing timer lifecycle: started=%v canceled=%v", startedTimer, len(canceledTimerIDs) > 0)
	}
	for _, ev := range events {
		if ev.EventType == enumspb.EVENT_TYPE_TIMER_FIRED && canceledTimerIDs[ev.GetTimerFiredEventAttributes().GetTimerId()] {
			t.Fatal("the 3s timer fired even though it was canceled")
		}
	}
}

func TestSignalsAndSignalWithStart(t *testing.T) {
	t.Parallel()
	const wfName = "signal-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		ch := workflow.GetSignalChannel(ctx, "input")
		var values []string
		for {
			var value string
			ch.Receive(ctx, &value)
			values = append(values, value)
			if value == "done" {
				return strings.Join(values, ","), nil
			}
		}
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	options := client.StartWorkflowOptions{ID: "signals", TaskQueue: testTaskQueue}
	ctx, cancel := rpcCtx(5 * time.Second)
	run, err := e.client.SignalWithStartWorkflow(ctx, "signals", "input", "first", options, wfName)
	cancel()
	if err != nil {
		t.Fatalf("signal-with-start new execution: %v", err)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	_, err = e.client.SignalWithStartWorkflow(ctx, "signals", "input", "second", options, wfName)
	cancel()
	if err != nil {
		t.Fatalf("signal-with-start existing execution: %v", err)
	}
	for _, value := range []string{"third", "done"} {
		ctx, cancel = rpcCtx(5 * time.Second)
		err = e.client.SignalWorkflow(ctx, "signals", run.GetRunID(), "input", value)
		cancel()
		if err != nil {
			t.Fatalf("signal %q: %v", value, err)
		}
	}
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "first,second,third,done" {
		t.Fatalf("signal order = %q, want first,second,third,done", out)
	}
}

func TestSelectorSignalOrTimer(t *testing.T) {
	t.Parallel()
	const wfName = "selector-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		signal := workflow.GetSignalChannel(ctx, "select-me")
		timer := workflow.NewTimer(ctx, 500*time.Millisecond)
		selector := workflow.NewSelector(ctx)
		winner := ""
		selector.AddReceive(signal, func(ch workflow.ReceiveChannel, _ bool) {
			var value string
			ch.Receive(ctx, &value)
			winner = "signal:" + value
		})
		selector.AddFuture(timer, func(f workflow.Future) {
			if err := f.Get(ctx, nil); err == nil {
				winner = "timer"
			}
		})
		selector.Select(ctx)
		return winner, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	signalRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "selector-signal"}, wfName)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, signalRun.GetID(), signalRun.GetRunID(), "select-me", "first"); err != nil {
		cancel()
		t.Fatalf("signal selector workflow: %v", err)
	}
	cancel()
	var winner string
	if err := getWorkflowResult(t, signalRun, &winner); err != nil {
		t.Fatalf("signal-first result: %v", err)
	}
	if winner != "signal:first" {
		t.Fatalf("signal-first winner = %q, want signal:first", winner)
	}

	timerRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "selector-timer"}, wfName)
	winner = ""
	if err := getWorkflowResult(t, timerRun, &winner); err != nil {
		t.Fatalf("timer-first result: %v", err)
	}
	if winner != "timer" {
		t.Fatalf("timer-first winner = %q, want timer", winner)
	}
}

func TestClientCancelWorkflow(t *testing.T) {
	t.Parallel()
	const wfName = "client-cancel-workflow"
	const actName = "cleanup-activity"

	var cleanups atomic.Int32
	cleanup := func(_ context.Context) (string, error) {
		cleanups.Add(1)
		return "cleaned", nil
	}
	wf := func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		ctx.Done().Receive(ctx, nil)
		cancelErr := ctx.Err()
		if cancelErr == nil {
			return errors.New("workflow context done without an error")
		}
		disconnected, _ := workflow.NewDisconnectedContext(ctx)
		var cleanupResult string
		if err := workflow.ExecuteActivity(disconnected, actName).Get(disconnected, &cleanupResult); err != nil {
			return fmt.Errorf("cleanup activity: %w", err)
		}
		if cleanupResult != "cleaned" {
			return fmt.Errorf("cleanup result = %q", cleanupResult)
		}
		return cancelErr
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, cleanup)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "client-cancel"}, wfName)
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.CancelWorkflow(ctx, run.GetID(), run.GetRunID()); err != nil {
		cancel()
		t.Fatalf("cancel workflow: %v", err)
	}
	cancel()
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("canceled workflow Get unexpectedly succeeded")
	}
	var canceledErr *temporal.CanceledError
	if !errors.As(err, &canceledErr) {
		t.Fatalf("error %T (%v) does not contain CanceledError", err, err)
	}
	if got := cleanups.Load(); got != 1 {
		t.Fatalf("cleanup activity calls = %d, want 1", got)
	}
	if got := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED {
		t.Fatalf("status = %s, want CANCELED", got)
	}
}

func TestTerminateWorkflow(t *testing.T) {
	t.Parallel()
	const wfName = "terminate-workflow"

	wf := func(ctx workflow.Context) error {
		return workflow.Sleep(ctx, 3*time.Second)
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "terminate"}, wfName)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.TerminateWorkflow(ctx, run.GetID(), run.GetRunID(), "test termination", "detail"); err != nil {
		cancel()
		t.Fatalf("terminate workflow: %v", err)
	}
	cancel()
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("terminated workflow Get unexpectedly succeeded")
	}
	var terminatedErr *temporal.TerminatedError
	if !errors.As(err, &terminatedErr) {
		t.Fatalf("error %T (%v) does not contain TerminatedError", err, err)
	}
	if got := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatalf("status = %s, want TERMINATED", got)
	}
}

func TestSideEffectAndMutableSideEffect(t *testing.T) {
	t.Parallel()
	const wfName = "side-effect-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		var side int
		if err := workflow.SideEffect(ctx, func(workflow.Context) any { return 42 }).Get(&side); err != nil {
			return "", err
		}
		equals := func(a, b any) bool { return a == b }
		var first, second string
		if err := workflow.MutableSideEffect(ctx, "config", func(workflow.Context) any { return "mutable" }, equals).Get(&first); err != nil {
			return "", err
		}
		if err := workflow.MutableSideEffect(ctx, "config", func(workflow.Context) any { return "mutable" }, equals).Get(&second); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d:%s:%s", side, first, second), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "side-effects"}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "42:mutable:mutable" {
		t.Fatalf("result = %q, want 42:mutable:mutable", out)
	}
}

func TestGetVersion(t *testing.T) {
	t.Parallel()
	const wfName = "version-workflow"

	wf := func(ctx workflow.Context) (int, error) {
		version := workflow.GetVersion(ctx, "change-1", workflow.DefaultVersion, 7)
		return int(version), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "get-version"}, wfName)
	var version int
	if err := getWorkflowResult(t, run, &version); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if version != 7 {
		t.Fatalf("version = %d, want 7", version)
	}
}

func TestLocalActivity(t *testing.T) {
	t.Parallel()
	const wfName = "local-activity-workflow"

	var flakyCalls atomic.Int32
	localOK := func(_ context.Context, value string) (string, error) {
		return "local:" + value, nil
	}
	localFlaky := func(_ context.Context) (string, error) {
		if flakyCalls.Add(1) == 1 {
			return "", errors.New("fail once")
		}
		return "retried", nil
	}
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
			StartToCloseTimeout: time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts:    2,
				InitialInterval:    100 * time.Millisecond,
				BackoffCoefficient: 1,
			},
		})
		var first, second string
		if err := workflow.ExecuteLocalActivity(ctx, localOK, "input").Get(ctx, &first); err != nil {
			return "", err
		}
		if err := workflow.ExecuteLocalActivity(ctx, localFlaky).Get(ctx, &second); err != nil {
			return "", err
		}
		return first + "/" + second, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "local-activity"}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "local:input/retried" {
		t.Fatalf("result = %q, want local:input/retried", out)
	}
	if got := flakyCalls.Load(); got != 2 {
		t.Fatalf("flaky local activity calls = %d, want 2", got)
	}
}

func TestAwaitAndAwaitWithTimeout(t *testing.T) {
	t.Parallel()
	const wfName = "await-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		ready := false
		late := false
		signals := workflow.GetSignalChannel(ctx, "input")
		workflow.Go(ctx, func(ctx workflow.Context) {
			var value string
			signals.Receive(ctx, &value)
			ready = true
			signals.Receive(ctx, &value)
			late = true
		})
		if err := workflow.Await(ctx, func() bool { return ready }); err != nil {
			return "", err
		}
		ok, err := workflow.AwaitWithTimeout(ctx, 500*time.Millisecond, func() bool { return late })
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("awaited:%v", ok), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "await"}, wfName)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "input", "ready"); err != nil {
		cancel()
		t.Fatalf("signal await workflow: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "awaited:false" {
		t.Fatalf("result = %q, want awaited:false", out)
	}
}

func TestWorkflowGoAndChannel(t *testing.T) {
	t.Parallel()
	const wfName = "coroutine-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		ch := workflow.NewChannel(ctx)
		workflow.Go(ctx, func(ctx workflow.Context) {
			ch.Send(ctx, "hello")
		})
		var out string
		ch.Receive(ctx, &out)
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "coroutines"}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out != "hello" {
		t.Fatalf("result = %q, want hello", out)
	}
}

func TestWorkflowApplicationError(t *testing.T) {
	t.Parallel()
	const wfName = "workflow-application-error"

	wf := func(ctx workflow.Context) error {
		return temporal.NewApplicationError("workflow bad", "WorkflowBad", "detail", 7)
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "workflow-error"}, wfName)
	err := getWorkflowResult(t, run, nil)
	if err == nil {
		t.Fatal("workflow unexpectedly succeeded")
	}
	var applicationErr *temporal.ApplicationError
	if !errors.As(err, &applicationErr) {
		t.Fatalf("error %T (%v) does not contain ApplicationError", err, err)
	}
	if applicationErr.Type() != "WorkflowBad" || applicationErr.Message() != "workflow bad" {
		t.Fatalf("application error = (%q, %q), want (WorkflowBad, workflow bad)", applicationErr.Type(), applicationErr.Message())
	}
	var detail string
	var number int
	if err := applicationErr.Details(&detail, &number); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	if detail != "detail" || number != 7 {
		t.Fatalf("details = (%q, %d), want (detail, 7)", detail, number)
	}
	if got := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_FAILED {
		t.Fatalf("status = %s, want FAILED", got)
	}
}

func TestWorkflowPanicRetriesWorkflowTask(t *testing.T) {
	t.Parallel()
	const wfName = "panic-workflow"

	wf := func(ctx workflow.Context) error {
		panic("boom")
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "panic"}, wfName)
	waitForCondition(t, "a WorkflowTaskFailed event", 5*time.Second, func() (bool, error) {
		events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
		for _, ev := range events {
			if ev.EventType == enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED {
				return true, nil
			}
		}
		return false, nil
	})
	if got := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("status = %s, want RUNNING", got)
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.TerminateWorkflow(ctx, run.GetID(), run.GetRunID(), "stop panic loop"); err != nil {
		cancel()
		t.Fatalf("terminate panicking workflow: %v", err)
	}
	cancel()
}

func TestUpsertSearchAttributesAndMemo(t *testing.T) {
	t.Parallel()
	const wfName = "upsert-attributes-workflow"
	keywordKey := temporal.NewSearchAttributeKeyKeyword("CustomKeywordField")

	wf := func(ctx workflow.Context) error {
		if err := workflow.UpsertTypedSearchAttributes(ctx, keywordKey.ValueSet("green")); err != nil {
			return err
		}
		return workflow.UpsertMemo(ctx, map[string]any{"note": "hello"})
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "upsert-attributes"}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	desc := describeWorkflow(t, e.client, run.GetID(), run.GetRunID())
	keyword, ok := desc.TypedSearchAttributes.GetKeyword(keywordKey)
	if !ok || keyword != "green" {
		t.Fatalf("typed search attribute = (%q, %v), want (green, true)", keyword, ok)
	}
	var memo string
	if err := desc.GetMemoValue("note", &memo); err != nil {
		t.Fatalf("decode memo: %v", err)
	}
	if memo != "hello" {
		t.Fatalf("memo note = %q, want hello", memo)
	}
}

func TestStartMemoAndTypedSearchAttributes(t *testing.T) {
	t.Parallel()
	const wfName = "start-attributes-workflow"
	keywordKey := temporal.NewSearchAttributeKeyKeyword("CustomKeywordField")

	wf := func(ctx workflow.Context) error { return nil }
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID:                    "start-attributes",
		Memo:                  map[string]any{"note": "start memo"},
		TypedSearchAttributes: temporal.NewSearchAttributes(keywordKey.ValueSet("blue")),
	}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	desc := describeWorkflow(t, e.client, run.GetID(), run.GetRunID())
	keyword, ok := desc.TypedSearchAttributes.GetKeyword(keywordKey)
	if !ok || keyword != "blue" {
		t.Fatalf("typed search attribute = (%q, %v), want (blue, true)", keyword, ok)
	}
	var memo string
	if err := desc.GetMemoValue("note", &memo); err != nil {
		t.Fatalf("decode memo: %v", err)
	}
	if memo != "start memo" {
		t.Fatalf("memo note = %q, want start memo", memo)
	}
}

func TestAsyncActivityCompletion(t *testing.T) {
	t.Parallel()
	const wfName = "async-activity-workflow"
	const actName = "async-activity"

	tokens := make(chan []byte, 2)
	asyncActivity := func(ctx context.Context) (string, error) {
		info := activity.GetInfo(ctx)
		tokens <- append([]byte(nil), info.TaskToken...)
		return "", activity.ErrResultPending
	}
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			ActivityID:          "async-activity-id",
			StartToCloseTimeout: 3 * time.Second,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
		})
		var out string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &out); err != nil {
			return "", err
		}
		return out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, asyncActivity)
	})

	tokenRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "async-token"}, wfName)
	token := receiveWithTimeout(t, tokens, "activity task token")
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.CompleteActivity(ctx, token, "token-result", nil); err != nil {
		cancel()
		t.Fatalf("complete activity by token: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, tokenRun, &out); err != nil {
		t.Fatalf("token workflow result: %v", err)
	}
	if out != "token-result" {
		t.Fatalf("token result = %q, want token-result", out)
	}

	byIDRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "async-by-id"}, wfName)
	_ = receiveWithTimeout(t, tokens, "second activity task token")
	ctx, cancel = rpcCtx(5 * time.Second)
	if err := e.client.CompleteActivityByID(ctx, temporalcompat.Namespace, byIDRun.GetID(), byIDRun.GetRunID(), "async-activity-id", "id-result", nil); err != nil {
		cancel()
		t.Fatalf("complete activity by ID: %v", err)
	}
	cancel()
	out = ""
	if err := getWorkflowResult(t, byIDRun, &out); err != nil {
		t.Fatalf("by-ID workflow result: %v", err)
	}
	if out != "id-result" {
		t.Fatalf("by-ID result = %q, want id-result", out)
	}
}

func TestGetWorkflowHistory(t *testing.T) {
	t.Parallel()
	const wfName = "history-workflow"

	wf := func(ctx workflow.Context) (string, error) { return "done", nil }
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "history"}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
	if len(events) == 0 {
		t.Fatal("history is empty")
	}
	if got := events[0].EventType; got != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
		t.Fatalf("first event = %s, want WorkflowExecutionStarted", got)
	}
	if got := events[len(events)-1].EventType; got != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED {
		t.Fatalf("last event = %s, want WorkflowExecutionCompleted", got)
	}
}

func TestGetWorkflowHandleAfterCompletion(t *testing.T) {
	t.Parallel()
	const wfName = "get-workflow-workflow"

	wf := func(ctx workflow.Context) (string, error) { return "completed", nil }
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "get-completed"}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	handle := e.client.GetWorkflow(context.Background(), run.GetID(), "")
	var out string
	if err := getWorkflowResult(t, handle, &out); err != nil {
		t.Fatalf("Get on completed execution: %v", err)
	}
	if out != "completed" {
		t.Fatalf("result = %q, want completed", out)
	}
}

func TestDuplicateWorkflowIDWhileRunning(t *testing.T) {
	t.Parallel()
	const wfName = "duplicate-id-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		ch := workflow.GetSignalChannel(ctx, "finish")
		var value string
		ch.Receive(ctx, &value)
		return value, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	first := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "duplicate-id", TaskQueue: testTaskQueue,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, wfName)
	ctx, cancel := rpcCtx(5 * time.Second)
	_, err := e.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: "duplicate-id", TaskQueue: testTaskQueue,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, wfName)
	cancel()
	if err == nil {
		t.Fatal("second start with the same running workflow ID unexpectedly succeeded")
	}
	var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
	if !errors.As(err, &alreadyStarted) {
		t.Fatalf("error %T (%v) is not WorkflowExecutionAlreadyStarted", err, err)
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	existing, err := e.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: "duplicate-id", TaskQueue: testTaskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, wfName)
	cancel()
	if err != nil {
		t.Fatalf("start with USE_EXISTING: %v", err)
	}
	if existing.GetRunID() != first.GetRunID() {
		t.Fatalf("USE_EXISTING run ID = %q, want existing run %q", existing.GetRunID(), first.GetRunID())
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, first.GetID(), first.GetRunID(), "finish", "done"); err != nil {
		cancel()
		t.Fatalf("finish first workflow: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, first, &out); err != nil {
		t.Fatalf("first workflow result: %v", err)
	}
	if out != "done" {
		t.Fatalf("first result = %q, want done", out)
	}
}

func TestWorkflowIDReuseAfterCompletion(t *testing.T) {
	t.Parallel()
	const wfName = "reuse-id-workflow"

	wf := func(ctx workflow.Context, value string) (string, error) { return value, nil }
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	first := startWorkflow(t, e, client.StartWorkflowOptions{ID: "reuse-id"}, wfName, "first")
	if err := getWorkflowResult(t, first, nil); err != nil {
		t.Fatalf("first workflow result: %v", err)
	}
	second := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "reuse-id", TaskQueue: testTaskQueue,
		WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, wfName, "second")
	if second.GetRunID() == first.GetRunID() {
		t.Fatalf("second start reused run ID %q", second.GetRunID())
	}
	var out string
	if err := getWorkflowResult(t, second, &out); err != nil {
		t.Fatalf("second workflow result: %v", err)
	}
	if out != "second" {
		t.Fatalf("second result = %q, want second", out)
	}
}

func TestQueries(t *testing.T) {
	t.Parallel()
	const wfName = "query-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		state := "waiting"
		if err := workflow.SetQueryHandler(ctx, "state", func() (string, error) { return state, nil }); err != nil {
			return "", err
		}
		ch := workflow.GetSignalChannel(ctx, "finish")
		var value string
		ch.Receive(ctx, &value)
		state = "done:" + value
		return state, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "queries"}, wfName)
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := rpcCtx(5 * time.Second)
	value, err := e.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "state")
	cancel()
	if err != nil {
		t.Fatalf("query running workflow: %v", err)
	}
	var state string
	if err := value.Get(&state); err != nil {
		t.Fatalf("decode running query result: %v", err)
	}
	if state != "waiting" {
		t.Fatalf("running query state = %q, want waiting", state)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "finish", "signal"); err != nil {
		cancel()
		t.Fatalf("finish query workflow: %v", err)
	}
	cancel()
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	value, err = e.client.QueryWorkflow(ctx, run.GetID(), run.GetRunID(), "state")
	cancel()
	if err != nil {
		t.Fatalf("query completed workflow: %v", err)
	}
	state = ""
	if err := value.Get(&state); err != nil {
		t.Fatalf("decode completed query result: %v", err)
	}
	if state != "done:signal" {
		t.Fatalf("completed query state = %q, want done:signal", state)
	}
}

func TestUpdates(t *testing.T) {
	t.Parallel()
	const wfName = "update-workflow"

	wf := func(ctx workflow.Context) (int, error) {
		counter := 0
		err := workflow.SetUpdateHandlerWithOptions(
			ctx,
			"add",
			func(ctx workflow.Context, value int) (int, error) {
				counter += value
				return counter, nil
			},
			workflow.UpdateHandlerOptions{Validator: func(value int) error {
				if value < 0 {
					return fmt.Errorf("invalid addend: %d", value)
				}
				return nil
			}},
		)
		if err != nil {
			return 0, err
		}
		ch := workflow.GetSignalChannel(ctx, "finish")
		var ignored string
		ch.Receive(ctx, &ignored)
		return counter, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "updates"}, wfName)
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := rpcCtx(5 * time.Second)
	accepted, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: "add-3", WorkflowID: run.GetID(), RunID: run.GetRunID(), UpdateName: "add",
		Args: []any{3}, WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	cancel()
	if err != nil {
		t.Fatalf("accepted update call: %v", err)
	}
	var updated int
	ctx, cancel = rpcCtx(5 * time.Second)
	err = accepted.Get(ctx, &updated)
	cancel()
	if err != nil {
		t.Fatalf("accepted update result: %v", err)
	}
	if updated != 3 {
		t.Fatalf("accepted update result = %d, want 3", updated)
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	rejected, err := e.client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		UpdateID: "add-negative", WorkflowID: run.GetID(), RunID: run.GetRunID(), UpdateName: "add",
		Args: []any{-1}, WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	cancel()
	if err != nil {
		t.Fatalf("rejected update call: %v", err)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	err = rejected.Get(ctx, nil)
	cancel()
	if err == nil {
		t.Fatal("negative update unexpectedly passed validation")
	}

	ctx, cancel = rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "finish", "done"); err != nil {
		cancel()
		t.Fatalf("finish update workflow: %v", err)
	}
	cancel()
	var final int
	if err := getWorkflowResult(t, run, &final); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if final != 3 {
		t.Fatalf("final counter = %d, want 3 (rejected update must not mutate state)", final)
	}
}

func TestChildWorkflow(t *testing.T) {
	t.Parallel()
	const parentName = "parent-workflow"
	const childName = "child-workflow"

	child := func(ctx workflow.Context, value string) (string, error) {
		return "child:" + value, nil
	}
	parent := func(ctx workflow.Context, value string) (string, error) {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			WorkflowID:         "child-of-parent",
			WorkflowRunTimeout: 2 * time.Second,
		})
		var out string
		if err := workflow.ExecuteChildWorkflow(ctx, childName, value).Get(ctx, &out); err != nil {
			return "", err
		}
		return "parent:" + out, nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, parentName, parent)
		registerWorkflow(reg, childName, child)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "parent"}, parentName, "input")
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("parent workflow result: %v", err)
	}
	if out != "parent:child:input" {
		t.Fatalf("result = %q, want parent:child:input", out)
	}
}

func TestContinueAsNew(t *testing.T) {
	t.Parallel()
	const wfName = "continue-as-new-workflow"

	wf := func(ctx workflow.Context, iteration int) (string, error) {
		if iteration == 0 {
			return "", workflow.NewContinueAsNewError(ctx, wfName, iteration+1)
		}
		return fmt.Sprintf("done-%d", iteration), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "continue-as-new"}, wfName, 0)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("continued workflow result: %v", err)
	}
	if out != "done-1" {
		t.Fatalf("result = %q, want done-1", out)
	}
}

func TestSignalAndCancelExternalWorkflow(t *testing.T) {
	t.Parallel()
	const sourceName = "external-source-workflow"
	const targetName = "external-target-workflow"

	target := func(ctx workflow.Context) error {
		ch := workflow.GetSignalChannel(ctx, "input")
		var value string
		ch.Receive(ctx, &value)
		ctx.Done().Receive(ctx, nil)
		return ctx.Err()
	}
	source := func(ctx workflow.Context, targetID string) (string, error) {
		if err := workflow.SignalExternalWorkflow(ctx, targetID, "", "input", "go").Get(ctx, nil); err != nil {
			return "", err
		}
		if err := workflow.RequestCancelExternalWorkflow(ctx, targetID, "").Get(ctx, nil); err != nil {
			return "", err
		}
		return "signaled-and-cancel-requested", nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, sourceName, source)
		registerWorkflow(reg, targetName, target)
	})

	targetRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "external-target"}, targetName)
	sourceRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: "external-source"}, sourceName, targetRun.GetID())
	var out string
	if err := getWorkflowResult(t, sourceRun, &out); err != nil {
		t.Fatalf("source workflow result: %v", err)
	}
	if out != "signaled-and-cancel-requested" {
		t.Fatalf("source result = %q, want signaled-and-cancel-requested", out)
	}
	err := getWorkflowResult(t, targetRun, nil)
	if err == nil {
		t.Fatal("target workflow unexpectedly completed successfully")
	}
	var canceledErr *temporal.CanceledError
	if !errors.As(err, &canceledErr) {
		t.Fatalf("target error %T (%v) does not contain CanceledError", err, err)
	}
}

func TestWorkflowExecutionAndRunTimeouts(t *testing.T) {
	t.Parallel()
	const wfName = "workflow-timeout-workflow"

	wf := func(ctx workflow.Context) error {
		return workflow.Sleep(ctx, 3*time.Second)
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	for _, tc := range []struct {
		name    string
		options client.StartWorkflowOptions
	}{
		{name: "execution", options: client.StartWorkflowOptions{ID: "workflow-execution-timeout", WorkflowExecutionTimeout: time.Second}},
		{name: "run", options: client.StartWorkflowOptions{ID: "workflow-run-timeout", WorkflowRunTimeout: time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.options.TaskQueue = testTaskQueue
			run := startWorkflow(t, e, tc.options, wfName)
			err := getWorkflowResult(t, run, nil)
			if err == nil {
				t.Fatal("timed-out workflow Get unexpectedly succeeded")
			}
			var timeoutErr *temporal.TimeoutError
			if !errors.As(err, &timeoutErr) {
				t.Fatalf("error %T (%v) does not contain TimeoutError", err, err)
			}
			if got := describeWorkflow(t, e.client, run.GetID(), run.GetRunID()).Status; got != enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT {
				t.Fatalf("status = %s, want TIMED_OUT", got)
			}
		})
	}
}

func TestWorkflowRetryPolicy(t *testing.T) {
	t.Parallel()
	const wfName = "workflow-retry-workflow"

	wf := func(ctx workflow.Context) (string, error) {
		attempt := workflow.GetInfo(ctx).Attempt
		if attempt == 1 {
			return "", errors.New("first workflow attempt failed")
		}
		return fmt.Sprintf("ok-%d", attempt), nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "workflow-retry", TaskQueue: testTaskQueue,
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2, InitialInterval: 100 * time.Millisecond, BackoffCoefficient: 1},
	}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("retried workflow result: %v", err)
	}
	if out != "ok-2" {
		t.Fatalf("result = %q, want ok-2", out)
	}
}

// TestWorkflowRetryAfterRunTimeout checks the retry of a run that timed
// out: the next run's continued failure is a Temporal server's workflow
// timeout failure, with the server as its source.
func TestWorkflowRetryAfterRunTimeout(t *testing.T) {
	t.Parallel()
	const wfName = "workflow-retry-timeout-workflow"

	wf := func(ctx workflow.Context) (int32, error) {
		attempt := workflow.GetInfo(ctx).Attempt
		if attempt == 1 {
			if err := workflow.Sleep(ctx, 5*time.Second); err != nil {
				return 0, err
			}
		}
		return attempt, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "workflow-retry-timeout", WorkflowRunTimeout: 500 * time.Millisecond,
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2, InitialInterval: 100 * time.Millisecond, BackoffCoefficient: 1},
	}, wfName)
	var attempt int32
	if err := getWorkflowResult(t, run, &attempt); err != nil {
		t.Fatalf("retried workflow result: %v", err)
	}
	if attempt != 2 {
		t.Fatalf("attempt = %d, want 2", attempt)
	}
	events := collectHistory(t, e.client, run.GetID(), "")
	f := events[0].GetWorkflowExecutionStartedEventAttributes().GetContinuedFailure()
	if f.GetMessage() != "workflow timeout" || f.GetSource() != "Server" || f.GetTimeoutFailureInfo().GetTimeoutType() != enumspb.TIMEOUT_TYPE_START_TO_CLOSE {
		t.Fatalf("continued failure = %v, want the server's workflow timeout", f)
	}
}

func TestCronSchedule(t *testing.T) {
	t.Parallel()
	const wfName = "cron-workflow"
	const actName = "cron-activity"

	var calls atomic.Int32
	cronActivity := func(_ context.Context) error {
		calls.Add(1)
		return nil
	}
	wf := func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		return workflow.ExecuteActivity(ctx, actName).Get(ctx, nil)
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, cronActivity)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID: "cron", TaskQueue: testTaskQueue, CronSchedule: "@every 2s",
	}, wfName)
	// The first run waits for the schedule's first time, as on a Temporal
	// server: with "@every 2s" the runs start about 2s and 4s in.
	waitForCondition(t, "two cron runs", 8*time.Second, func() (bool, error) {
		return calls.Load() >= 2, nil
	})
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.TerminateWorkflow(ctx, run.GetID(), "", "cron test finished"); err != nil {
		cancel()
		t.Fatalf("terminate cron workflow: %v", err)
	}
	cancel()
}

func TestListAndCountWorkflow(t *testing.T) {
	t.Parallel()
	const typeA = "list-type-a"
	const typeB = "list-type-b"

	wf := func(ctx workflow.Context) error { return nil }
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, typeA, wf)
		registerWorkflow(reg, typeB, wf)
	})

	runA := startWorkflow(t, e, client.StartWorkflowOptions{ID: "list-a"}, typeA)
	runB := startWorkflow(t, e, client.StartWorkflowOptions{ID: "list-b"}, typeB)
	if err := getWorkflowResult(t, runA, nil); err != nil {
		t.Fatalf("type A result: %v", err)
	}
	if err := getWorkflowResult(t, runB, nil); err != nil {
		t.Fatalf("type B result: %v", err)
	}
	query := "WorkflowType = '" + typeA + "'"
	ctx, cancel := rpcCtx(5 * time.Second)
	list, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: query})
	cancel()
	if err != nil {
		t.Fatalf("list workflows: %v", err)
	}
	if len(list.GetExecutions()) != 1 {
		t.Fatalf("list returned %d executions, want 1", len(list.GetExecutions()))
	}
	if got := list.GetExecutions()[0].GetType().GetName(); got != typeA {
		t.Fatalf("listed type = %q, want %q", got, typeA)
	}
	ctx, cancel = rpcCtx(5 * time.Second)
	count, err := e.client.CountWorkflow(ctx, &workflowservice.CountWorkflowExecutionsRequest{Query: query})
	cancel()
	if err != nil {
		t.Fatalf("count workflows: %v", err)
	}
	if count.GetCount() != 1 {
		t.Fatalf("count = %d, want 1", count.GetCount())
	}
}

func TestWorkerRestartReplaysFullHistory(t *testing.T) {
	t.Parallel()
	const wfName = "restart-workflow"
	const actName = "restart-activity"

	activityDone := make(chan string, 1)
	act := func(_ context.Context) (string, error) {
		activityDone <- "done"
		return "activity", nil
	}
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		var activityResult string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &activityResult); err != nil {
			return "", err
		}
		ch := workflow.GetSignalChannel(ctx, "finish")
		var signal string
		ch.Receive(ctx, &signal)
		return activityResult + ":" + signal, nil
	}
	register := func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, act)
	}
	e := newEnv(t, register)

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "worker-restart"}, wfName)
	receiveWithTimeout(t, activityDone, "first activity completion")
	time.Sleep(300 * time.Millisecond)
	e.worker.Stop()

	w2 := worker.New(e.client, testTaskQueue, worker.Options{})
	register(w2)
	if err := w2.Start(); err != nil {
		t.Fatalf("start replacement worker: %v", err)
	}
	defer w2.Stop()
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "finish", "signal"); err != nil {
		cancel()
		t.Fatalf("signal after worker restart: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("workflow result after restart: %v", err)
	}
	if out != "activity:signal" {
		t.Fatalf("result = %q, want activity:signal", out)
	}
}

func TestSessions(t *testing.T) {
	t.Parallel()
	const wfName = "session-workflow"
	const actName = "session-activity"

	var calls atomic.Int32
	activityQueues := make(chan string, 2)
	sessionActivity := func(ctx context.Context, value string) (string, error) {
		calls.Add(1)
		activityQueues <- activity.GetInfo(ctx).TaskQueue
		return "activity:" + value, nil
	}
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second})
		sessionCtx, err := workflow.CreateSession(ctx, &workflow.SessionOptions{
			ExecutionTimeout: 3 * time.Second,
			CreationTimeout:  time.Second,
			HeartbeatTimeout: time.Second,
		})
		if err != nil {
			return "", err
		}
		defer workflow.CompleteSession(sessionCtx)
		var first, second string
		if err := workflow.ExecuteActivity(sessionCtx, actName, "one").Get(sessionCtx, &first); err != nil {
			return "", err
		}
		if err := workflow.ExecuteActivity(sessionCtx, actName, "two").Get(sessionCtx, &second); err != nil {
			return "", err
		}
		return first + "/" + second, nil
	}
	e := newEnvWithWorkerOptions(t, worker.Options{EnableSessionWorker: true}, func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, sessionActivity)
	})

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "sessions"}, wfName)
	var out string
	if err := getWorkflowResult(t, run, &out); err != nil {
		t.Fatalf("session workflow result: %v", err)
	}
	if out != "activity:one/activity:two" {
		t.Fatalf("result = %q, want activity:one/activity:two", out)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("session activity calls = %d, want 2", got)
	}
	firstQueue := receiveWithTimeout(t, activityQueues, "first session activity task queue")
	secondQueue := receiveWithTimeout(t, activityQueues, "second session activity task queue")
	if firstQueue == "" || secondQueue == "" {
		t.Fatalf("empty session activity task queue: %q, %q", firstQueue, secondQueue)
	}
	if firstQueue != secondQueue {
		t.Fatalf("session activities used task queues %q and %q, want the same queue", firstQueue, secondQueue)
	}
	if firstQueue == testTaskQueue || strings.HasSuffix(firstQueue, "__internal_session_creation") {
		t.Fatalf("session activities used non-session task queue %q", firstQueue)
	}
}
