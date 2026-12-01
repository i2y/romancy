package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

func createResumableInstanceForTest(t *testing.T, app *App, instanceID string, input any, updatedAt time.Time) {
	t.Helper()
	inputData, err := json.Marshal(input)
	require.NoError(t, err)
	require.NoError(t, app.Storage().CreateInstance(context.Background(), &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: "resumption_slots_block",
		Status:       storage.StatusRunning,
		InputData:    inputData,
		StartedAt:    updatedAt,
		UpdatedAt:    updatedAt,
	}))
}

func requireInstancesStatusWithin(t *testing.T, app *App, instanceIDs []string, status storage.WorkflowStatus, within time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, instanceID := range instanceIDs {
			inst, err := app.Storage().GetInstance(context.Background(), instanceID)
			if err != nil || inst == nil || inst.Status != status {
				return false
			}
		}
		return true
	}, within, 10*time.Millisecond, "instances %v did not become %s", instanceIDs, status)
}

func TestStaleLockTimeoutSetsRunLease(t *testing.T) {
	app, cleanup := createTestApp(t, WithStaleLockTimeout(30*time.Second))
	defer cleanup()

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)

	blocking := DefineActivity("lease_timeout_block", func(ctx context.Context, _ struct{}) (struct{}, error) {
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
			return struct{}{}, nil
		case <-ctx.Done():
			return struct{}{}, ctx.Err()
		}
	}, WithTransactional[struct{}, struct{}](false))
	wf := DefineWorkflow("lease_timeout_run", func(ctx *WorkflowContext, _ struct{}) (struct{}, error) {
		return blocking.Execute(ctx, struct{}{})
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, wf, struct{}{})
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the run's blocking activity did not start")
	}

	inst, err := app.Storage().GetInstance(context.Background(), instanceID)
	require.NoError(t, err)
	require.NotNil(t, inst)
	require.NotNil(t, inst.LockExpiresAt)
	remaining := time.Until(*inst.LockExpiresAt)
	require.GreaterOrEqual(t, remaining, 20*time.Second, "the run's lease is shorter than the configured stale-lock timeout")
	require.LessOrEqual(t, remaining, 31*time.Second, "the run's lease did not follow WithStaleLockTimeout")

	releaseRun()
	requireInstancesStatusWithin(t, app, []string{instanceID}, storage.StatusCompleted, 3*time.Second)
}

func TestResumptionClaimsOnlyFreeSlots(t *testing.T) {
	app, cleanup := createTestApp(t,
		WithMaxConcurrentResumptions(2),
		WithWorkflowResumptionInterval(20*time.Millisecond),
	)
	defer cleanup()

	started := make(chan struct{}, 5)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRuns := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRuns)

	blocking := DefineActivity("resumption_slots_activity", func(ctx context.Context, _ struct{}) (struct{}, error) {
		started <- struct{}{}
		select {
		case <-release:
			return struct{}{}, nil
		case <-ctx.Done():
			return struct{}{}, ctx.Err()
		}
	}, WithTransactional[struct{}, struct{}](false))
	wf := DefineWorkflow("resumption_slots_block", func(ctx *WorkflowContext, _ struct{}) (struct{}, error) {
		return blocking.Execute(ctx, struct{}{})
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(context.Background()))

	now := time.Now()
	instanceIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		instanceID := fmt.Sprintf("resumption-slot-%c", 'a'+i)
		instanceIDs = append(instanceIDs, instanceID)
		createResumableInstanceForTest(t, app, instanceID, struct{}{}, now.Add(time.Duration(i)*time.Second))
	}
	app.WakeResumption()

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d resumption runs started", i)
		}
	}

	countLocked := func() int {
		locked := 0
		for _, instanceID := range instanceIDs {
			inst, err := app.Storage().GetInstance(context.Background(), instanceID)
			if err == nil && inst != nil && inst.LockedBy != "" {
				locked++
			}
		}
		return locked
	}
	require.Never(t, func() bool { return countLocked() > 2 }, 300*time.Millisecond, 10*time.Millisecond,
		"more instances were leased than the free resumption slots")
	require.Equal(t, 2, countLocked(), "the two blocked runs should be the only locked instances")

	releaseRuns()
	requireInstancesStatusWithin(t, app, instanceIDs, storage.StatusCompleted, 5*time.Second)
}

type resumptionHeadOfLineInput struct {
	Block bool `json:"block"`
}

func createHeadOfLineInstanceForTest(t *testing.T, app *App, instanceID string, input resumptionHeadOfLineInput, updatedAt time.Time) {
	t.Helper()
	inputData, err := json.Marshal(input)
	require.NoError(t, err)
	require.NoError(t, app.Storage().CreateInstance(context.Background(), &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: "resumption_head_of_line",
		Status:       storage.StatusRunning,
		InputData:    inputData,
		StartedAt:    updatedAt,
		UpdatedAt:    updatedAt,
	}))
}

func TestResumptionHasNoHeadOfLineWait(t *testing.T) {
	app, cleanup := createTestApp(t,
		WithMaxConcurrentResumptions(2),
		WithWorkflowResumptionInterval(20*time.Millisecond),
	)
	defer cleanup()

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)

	gate := DefineActivity("resumption_head_of_line_activity", func(ctx context.Context, input resumptionHeadOfLineInput) (string, error) {
		if !input.Block {
			return "fast", nil
		}
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
			return "released", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, WithTransactional[resumptionHeadOfLineInput, string](false))
	wf := DefineWorkflow("resumption_head_of_line", func(ctx *WorkflowContext, input resumptionHeadOfLineInput) (string, error) {
		return gate.Execute(ctx, input)
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(context.Background()))

	now := time.Now()
	blockingID := "resumption-head-blocking"
	createHeadOfLineInstanceForTest(t, app, blockingID, resumptionHeadOfLineInput{Block: true}, now.Add(-4*time.Second))
	fastIDs := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		instanceID := fmt.Sprintf("resumption-head-fast-%c", 'a'+i)
		fastIDs = append(fastIDs, instanceID)
		createHeadOfLineInstanceForTest(t, app, instanceID, resumptionHeadOfLineInput{}, now.Add(time.Duration(i-3)*time.Second))
	}
	app.WakeResumption()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the blocking run did not start")
	}
	requireInstancesStatusWithin(t, app, fastIDs, storage.StatusCompleted, 4*time.Second)

	inst, err := app.Storage().GetInstance(context.Background(), blockingID)
	require.NoError(t, err)
	require.NotNil(t, inst)
	require.Equal(t, storage.StatusRunning, inst.Status, "the blocking run finished while the test expected it to block")
	require.NotEmpty(t, inst.LockedBy, "the blocking run does not hold its instance lock")

	releaseRun()
	requireInstancesStatusWithin(t, app, []string{blockingID}, storage.StatusCompleted, 3*time.Second)
}

// A run that aborts leaves its instance runnable at once. No slot may claim it
// again before the poll interval ends: an error that lasts would keep every
// free slot replaying the instance.
func TestResumptionDoesNotRetryAnAbortedRunAtOnce(t *testing.T) {
	const interval = 200 * time.Millisecond
	app, cleanup := createTestApp(t,
		WithMaxConcurrentResumptions(4),
		WithWorkflowResumptionInterval(interval),
	)
	defer cleanup()

	var runs atomic.Int32
	wf := DefineWorkflow("resumption_aborts", func(ctx *WorkflowContext, _ struct{}) (struct{}, error) {
		runs.Add(1)
		return struct{}{}, fmt.Errorf("storage went away: %w", ErrRunAborted)
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(context.Background()))

	require.NoError(t, app.Storage().CreateInstance(context.Background(), &storage.WorkflowInstance{
		InstanceID:   "resumption-aborts",
		WorkflowName: "resumption_aborts",
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
	}))
	app.WakeResumption()

	require.Eventually(t, func() bool { return runs.Load() >= 1 }, 3*time.Second, 5*time.Millisecond)
	time.Sleep(4 * interval)
	// About one run per interval: the first, then at most one more per
	// interval (and one spare for timing).
	require.LessOrEqual(t, runs.Load(), int32(6), "an aborted run was retried at once, again and again")

	inst, err := app.Storage().GetInstance(context.Background(), "resumption-aborts")
	require.NoError(t, err)
	require.Equal(t, storage.StatusRunning, inst.Status, "an aborted run must leave its instance running")
}

// A run that fails leaves its instance failed, so its slot goes back at once:
// the runs of the other instances do not wait a poll interval behind it.
func TestResumptionFailedRunGivesItsSlotBackAtOnce(t *testing.T) {
	const interval = time.Second
	app, cleanup := createTestApp(t,
		WithMaxConcurrentResumptions(1),
		WithWorkflowResumptionInterval(interval),
	)
	defer cleanup()

	wf := DefineWorkflow("resumption_fails", func(ctx *WorkflowContext, _ struct{}) (struct{}, error) {
		return struct{}{}, errors.New("boom")
	})
	RegisterWorkflow(app, wf)

	require.NoError(t, app.Start(context.Background()))

	ids := []string{"fails-1", "fails-2", "fails-3", "fails-4"}
	for _, id := range ids {
		require.NoError(t, app.Storage().CreateInstance(context.Background(), &storage.WorkflowInstance{
			InstanceID:   id,
			WorkflowName: "resumption_fails",
			Status:       storage.StatusRunning,
			InputData:    []byte(`{}`),
		}))
	}
	app.WakeResumption()

	// One slot and four failing runs: held for an interval after each run,
	// the last would fail three intervals after the first.
	require.Eventually(t, func() bool {
		for _, id := range ids {
			inst, err := app.Storage().GetInstance(context.Background(), id)
			if err != nil || inst.Status != storage.StatusFailed {
				return false
			}
		}
		return true
	}, 1500*time.Millisecond, 10*time.Millisecond, "failed runs held their slot")
}
