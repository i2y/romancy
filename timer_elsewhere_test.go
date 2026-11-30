package romancy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// createTimerElsewhere stores an instance of a workflow no app in the test
// registers, waiting for a timer that expires at expiresAt.
func createTimerElsewhere(t *testing.T, s storage.Storage, instanceID string, expiresAt time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.CreateInstance(ctx, &storage.WorkflowInstance{
		InstanceID: instanceID, WorkflowName: "run_by_another_worker",
		Status: storage.StatusWaitingForTimer, InputData: []byte(`{}`),
	}))
	require.NoError(t, s.RegisterTimerSubscription(ctx, &storage.TimerSubscription{
		InstanceID: instanceID, TimerID: "sleep:1", ActivityID: "sleep:1", ExpiresAt: expiresAt,
	}))
}

// The leader fires the timers of workflows it does not run: only the leader
// checks timers, so a timer it left alone would wait for a leader that runs
// the workflow. The instance is left running and unlocked, for a worker that
// runs the workflow to resume.
func TestTimerOfWorkflowRunElsewhereFires(t *testing.T) {
	app, cleanup := replayTestApp(t)
	defer cleanup()
	ctx := context.Background()
	s := app.Storage()
	const id = "timer-elsewhere-1"
	createTimerElsewhere(t, s, id, time.Now().Add(-time.Second))

	require.Eventually(t, func() bool { return countTimers(t, s, id) == 0 },
		5*time.Second, 20*time.Millisecond, "the timer of a workflow this worker does not run never fired")
	// The lock is released after the timer's transaction commits.
	require.Eventually(t, func() bool {
		inst, err := s.GetInstance(ctx, id)
		return err == nil && inst != nil && inst.LockedBy == ""
	}, 5*time.Second, 20*time.Millisecond, "the instance was left locked")
	inst, err := s.GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, storage.StatusRunning, inst.Status)
	events, _, err := s.GetHistoryPaginated(ctx, id, 0, 10)
	require.NoError(t, err)
	require.Len(t, events, 1, "the timer's completion was not recorded")
	require.Equal(t, "sleep:1", events[0].ActivityID)
}

// A batch of expired timers holds the oldest ones. Timers of workflows this
// worker does not run must not keep the timers behind them from firing.
func TestTimerOfWorkflowRunElsewhereDoesNotBlockLaterTimers(t *testing.T) {
	app, cleanup := startTimingTestApp(t, WithMaxTimersPerBatch(1))
	defer cleanup()
	ctx := context.Background()
	wf := DefineWorkflow("timing_after_elsewhere", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Sleep(ctx, 500*time.Millisecond); err != nil {
			return "", err
		}
		return "awake", nil
	})
	RegisterWorkflow(app, wf)

	createTimerElsewhere(t, app.Storage(), "timer-elsewhere-2", time.Now().Add(200*time.Millisecond))
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)

	inst := completedInstance(t, ctx, app, id, 5*time.Second)
	require.Equal(t, "awake", timingStringOutput(t, inst))
}
