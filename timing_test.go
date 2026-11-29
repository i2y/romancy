package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// startTimingTestApp starts an app whose periodic leader sweeps are too slow
// to make any of these tests pass: only the deadline-aware loops and the
// after-run restarts can.
func startTimingTestApp(t *testing.T, opts ...Option) (*App, func()) {
	t.Helper()
	base := []Option{
		WithTimerCheckInterval(time.Hour),
		WithMessageCheckInterval(time.Hour),
		WithEventTimeoutInterval(time.Hour),
		WithRecurCheckInterval(time.Hour),
		WithStaleLockInterval(time.Hour),
		WithWorkflowResumptionInterval(20 * time.Millisecond),
	}
	app, cleanup := createTestApp(t, append(base, opts...)...)
	require.NoError(t, app.Start(context.Background()))
	require.Eventually(t, app.isLeader.Load, 2*time.Second, 10*time.Millisecond, "the app did not become leader")
	return app, cleanup
}

func timingStringOutput(t *testing.T, inst *storage.WorkflowInstance) string {
	t.Helper()
	var out string
	require.NoError(t, json.Unmarshal(inst.OutputData, &out))
	return out
}

func completedInstance(t *testing.T, ctx context.Context, app *App, instanceID string, timeout time.Duration) *storage.WorkflowInstance {
	t.Helper()
	require.True(t, waitForStatus(t, ctx, app, instanceID, storage.StatusCompleted, timeout), "instance %s did not complete", instanceID)
	inst, err := app.Storage().GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.NotNil(t, inst)
	return inst
}

func TestSleepEndsAtDeadlineWithoutPolling(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("timing_sleep_once", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Sleep(ctx, 400*time.Millisecond); err != nil {
			return "", err
		}
		return "awake", nil
	})
	RegisterWorkflow(app, wf)

	started := time.Now()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	inst := completedInstance(t, ctx, app, id, 2500*time.Millisecond)
	elapsed := time.Since(started)
	require.Equal(t, "awake", timingStringOutput(t, inst))
	require.GreaterOrEqual(t, elapsed, 400*time.Millisecond, "the timer fired before its deadline")
	require.Less(t, elapsed, 2500*time.Millisecond, "the timer waited for a periodic sweep")
}

func TestReceiveTimeoutEndsAtDeadlineWithoutPolling(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("timing_receive_timeout", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "timing-no-messages", ModeBroadcast); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "timing-no-messages", WithReceiveTimeout(400*time.Millisecond))
		if err != nil {
			var timeoutErr *ChannelMessageTimeoutError
			if errors.As(err, &timeoutErr) {
				return "timed out", nil
			}
			return "", err
		}
		return "", errors.New("a message arrived on a channel nobody publishes to")
	})
	RegisterWorkflow(app, wf)

	started := time.Now()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	inst := completedInstance(t, ctx, app, id, 2500*time.Millisecond)
	require.Equal(t, "timed out", timingStringOutput(t, inst))
	require.Less(t, time.Since(started), 2500*time.Millisecond, "the receive timeout waited for a periodic sweep")
}

func TestTimerKickReplansEarlierDeadline(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	longSleep := DefineWorkflow("timing_sleep_long", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Sleep(ctx, time.Hour); err != nil {
			return "", err
		}
		return "long awake", nil
	})
	shortSleep := DefineWorkflow("timing_sleep_short", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Sleep(ctx, 400*time.Millisecond); err != nil {
			return "", err
		}
		return "short awake", nil
	})
	RegisterWorkflow(app, longSleep)
	RegisterWorkflow(app, shortSleep)

	longID, err := StartWorkflow(ctx, app, longSleep, struct{}{})
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, longID, storage.StatusWaitingForTimer, 2*time.Second), "the long sleep did not suspend")

	started := time.Now()
	shortID, err := StartWorkflow(ctx, app, shortSleep, struct{}{})
	require.NoError(t, err)
	inst := completedInstance(t, ctx, app, shortID, 2500*time.Millisecond)
	require.Equal(t, "short awake", timingStringOutput(t, inst))
	require.Less(t, time.Since(started), 2500*time.Millisecond, "the earlier timer waited for the long timer's planned wake")
}

func TestRecurIterationsStartWithoutPolling(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	type iteration struct {
		N int `json:"n"`
	}
	wf := DefineWorkflow("timing_recur_immediate", func(ctx *WorkflowContext, in iteration) (string, error) {
		if in.N < 5 {
			_, err := Recur(ctx, iteration{N: in.N + 1})
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	started := time.Now()
	id, err := StartWorkflow(ctx, app, wf, iteration{})
	require.NoError(t, err)
	inst := completedInstance(t, ctx, app, id, 2*time.Second)
	require.Equal(t, "done", timingStringOutput(t, inst))
	require.Less(t, time.Since(started), 2*time.Second, "a recur iteration waited for the recur sweep")
}

func TestRecurAfterReceiveTimeoutStartsWithoutPolling(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	type iteration struct {
		N int `json:"n"`
	}
	wf := DefineWorkflow("timing_recur_receive", func(ctx *WorkflowContext, in iteration) (string, error) {
		if in.N >= 3 {
			return "done", nil
		}
		if err := Subscribe(ctx, "timing-recur-empty", ModeBroadcast); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "timing-recur-empty", WithReceiveTimeout(300*time.Millisecond))
		if err != nil {
			var timeoutErr *ChannelMessageTimeoutError
			if !errors.As(err, &timeoutErr) {
				return "", err
			}
			_, recurErr := Recur(ctx, iteration{N: in.N + 1})
			return "", recurErr
		}
		return "", errors.New("a message arrived on a channel nobody publishes to")
	})
	RegisterWorkflow(app, wf)

	started := time.Now()
	id, err := StartWorkflow(ctx, app, wf, iteration{})
	require.NoError(t, err)
	inst := completedInstance(t, ctx, app, id, 6*time.Second)
	require.Equal(t, "done", timingStringOutput(t, inst))
	require.Less(t, time.Since(started), 6*time.Second, "the receive timeouts or recur iterations waited for periodic sweeps")
}

func TestTimerCheckDoesNotSpinOnLockedInstance(t *testing.T) {
	base := []Option{
		WithTimerCheckInterval(time.Hour),
		WithMessageCheckInterval(time.Hour),
		WithEventTimeoutInterval(time.Hour),
		WithRecurCheckInterval(time.Hour),
		WithStaleLockInterval(time.Hour),
		WithWorkflowResumptionInterval(20 * time.Millisecond),
	}
	app, cleanup := createTestApp(t, base...)
	defer cleanup()
	var checks atomic.Int32
	app.timerCheckObserver = func() { checks.Add(1) }
	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	require.Eventually(t, app.isLeader.Load, 2*time.Second, 10*time.Millisecond, "the app did not become leader")

	wf := DefineWorkflow("timing_locked_timer", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Sleep(ctx, 400*time.Millisecond); err != nil {
			return "", err
		}
		return "awake", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForTimer, 2*time.Second), "the workflow did not suspend on its timer")

	otherHolder := storage.NewLockIdentity("other-worker")
	acquired, err := app.Storage().TryAcquireLock(ctx, id, otherHolder, 300)
	require.NoError(t, err)
	require.True(t, acquired, "the test could not lock the waiting instance")

	require.Eventually(t, func() bool { return checks.Load() > 0 }, 2500*time.Millisecond, 20*time.Millisecond, "the due timer was never checked")
	checks.Store(0)
	time.Sleep(3 * time.Second)
	require.LessOrEqual(t, int(checks.Load()), 15, "a locked instance made the timer loop spin")

	inst, err := app.Storage().GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, storage.StatusWaitingForTimer, inst.Status, "a timer locked by another holder was processed")
	require.Equal(t, 1, countTimers(t, app.Storage(), id), "the locked instance's timer was consumed")
}
