package romancy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

var staleTimerReplayRuns atomic.Int32

type staleTimerIteration struct {
	N int `json:"n"`
}

func readTimerRow(t *testing.T, s storage.Storage, instanceID, timerID string) (*storage.TimerSubscription, error) {
	t.Helper()
	var timer storage.TimerSubscription
	var expiresAt, createdAt sql.NullString
	var activityID sql.NullString
	err := s.DB().QueryRowContext(context.Background(), `
		SELECT id, instance_id, timer_id, expires_at, activity_id, created_at
		FROM workflow_timer_subscriptions
		WHERE instance_id = ? AND timer_id = ?
	`, instanceID, timerID).Scan(
		&timer.ID, &timer.InstanceID, &timer.TimerID, &expiresAt, &activityID, &createdAt,
	)
	if err != nil {
		return nil, err
	}
	if activityID.Valid {
		timer.ActivityID = activityID.String
	}
	parse := func(value sql.NullString) (time.Time, error) {
		if !value.Valid {
			return time.Time{}, nil
		}
		parsed, err := time.Parse("2006-01-02 15:04:05", value.String)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse timer time %q: %w", value.String, err)
		}
		return parsed, nil
	}
	if timer.ExpiresAt, err = parse(expiresAt); err != nil {
		return nil, err
	}
	if timer.CreatedAt, err = parse(createdAt); err != nil {
		return nil, err
	}
	return &timer, nil
}

func waitForParkedTimer(t *testing.T, ctx context.Context, app *App, instanceID, timerID string) *storage.TimerSubscription {
	t.Helper()
	var timer *storage.TimerSubscription
	require.Eventually(t, func() bool {
		inst, err := app.Storage().GetInstance(ctx, instanceID)
		if err != nil || inst == nil || inst.Status != storage.StatusWaitingForTimer || inst.LockedBy != "" {
			return false
		}
		timer, err = readTimerRow(t, app.Storage(), instanceID, timerID)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "instance %s did not park on %s unlocked", instanceID, timerID)
	return timer
}

// A timer row overtaken by a recur belongs to the iteration that registered
// it. Firing that stale read must neither consume nor complete the next
// iteration's timer, even though the timer ID is the same.
func TestStaleTimerFireDoesNotEndSleepAfterRecur(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("stale_timer_recur", func(ctx *WorkflowContext, in staleTimerIteration) (string, error) {
		if in.N == 0 {
			if err := Sleep(ctx, time.Second); err != nil {
				return "", err
			}
			_, err := Recur(ctx, staleTimerIteration{N: 1})
			return "", err
		}
		if err := Sleep(ctx, time.Hour); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, staleTimerIteration{})
	require.NoError(t, err)
	captured := *waitForParkedTimer(t, ctx, app, id, "sleep:1")

	var iterationTimer *storage.TimerSubscription
	require.Eventually(t, func() bool {
		inst, err := app.Storage().GetInstance(ctx, id)
		if err != nil || inst == nil || inst.Status != storage.StatusWaitingForTimer || inst.LockedBy != "" {
			return false
		}
		var input staleTimerIteration
		if err := json.Unmarshal(inst.InputData, &input); err != nil || input.N != 1 {
			return false
		}
		iterationTimer, err = readTimerRow(t, app.Storage(), id, "sleep:1")
		return err == nil && iterationTimer.ID != captured.ID &&
			iterationTimer.ExpiresAt.After(time.Now().UTC().Add(30*time.Minute))
	}, 5*time.Second, 10*time.Millisecond, "the instance did not park on its iteration-1 timer")

	require.NoError(t, app.handleExpiredTimer(ctx, &captured))

	inst, err := app.Storage().GetInstance(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, inst)
	require.Equal(t, storage.StatusWaitingForTimer, inst.Status)
	require.Empty(t, inst.OutputData, "the workflow completed")

	currentTimer, err := readTimerRow(t, app.Storage(), id, "sleep:1")
	require.NoError(t, err)
	require.Equal(t, iterationTimer.ID, currentTimer.ID)
	require.True(t, currentTimer.ExpiresAt.After(time.Now().UTC().Add(30*time.Minute)),
		"the iteration-1 timer deadline changed to %s", currentTimer.ExpiresAt)

	events, _, err := app.Storage().GetHistoryPaginated(ctx, id, 0, 100)
	require.NoError(t, err)
	for _, event := range events {
		require.NotEqual(t, "sleep:1", event.ActivityID, "the stale fire recorded the next iteration's first sleep")
	}
}

// A timer row another leader already fired is gone. Firing its stale read
// must not turn the instance's current wait back into a run.
func TestStaleTimerFireDoesNotReplayInstance(t *testing.T) {
	staleTimerReplayRuns.Store(0)
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("stale_timer_replay", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		staleTimerReplayRuns.Add(1)
		if err := Sleep(ctx, time.Second); err != nil {
			return "", err
		}
		if err := Sleep(ctx, time.Hour); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	captured := *waitForParkedTimer(t, ctx, app, id, "sleep:1")

	secondTimer := waitForParkedTimer(t, ctx, app, id, "sleep:2")
	runsBefore := staleTimerReplayRuns.Load()

	require.NoError(t, app.handleExpiredTimer(ctx, &captured))
	time.Sleep(300 * time.Millisecond)

	require.Equal(t, runsBefore, staleTimerReplayRuns.Load(), "the stale fire replayed the workflow")
	inst, err := app.Storage().GetInstance(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, inst)
	require.Equal(t, storage.StatusWaitingForTimer, inst.Status)

	currentTimer, err := readTimerRow(t, app.Storage(), id, "sleep:2")
	require.NoError(t, err)
	require.Equal(t, secondTimer.ID, currentTimer.ID)
	require.True(t, currentTimer.ExpiresAt.After(time.Now().UTC().Add(30*time.Minute)),
		"the sleep:2 timer deadline changed to %s", currentTimer.ExpiresAt)
}
