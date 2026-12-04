package romancy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/retry"
)

func TestActivityIdempotencyKeyFormat(t *testing.T) {
	activityPayload := []byte(`["romancy.activity.v1","instance-1",7,"charge:1"]`)
	activitySum := sha256.Sum256(activityPayload)
	require.Equal(t, hex.EncodeToString(activitySum[:]), activityIdempotencyKey("instance-1", 7, "charge:1"))

	compensationPayload := []byte(`["romancy.compensation.v1","instance-1",42]`)
	compensationSum := sha256.Sum256(compensationPayload)
	require.Equal(t, hex.EncodeToString(compensationSum[:]), compensationIdempotencyKey("instance-1", 42))
}

func nextActivityInfo(t *testing.T, infos <-chan ActivityInfo) ActivityInfo {
	t.Helper()
	select {
	case info := <-infos:
		return info
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for activity info")
		return ActivityInfo{}
	}
}

func requireSameActivityInfoKey(t *testing.T, infos []ActivityInfo) string {
	t.Helper()
	require.NotEmpty(t, infos)
	key := infos[0].IdempotencyKey
	require.NotEmpty(t, key)
	for _, info := range infos[1:] {
		require.Equal(t, key, info.IdempotencyKey)
	}
	return key
}

func TestActivityInfoIdempotencyKeySameAcrossRetries(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 3)
	var executions atomic.Int32
	act := DefineActivity("activity_info_retry", func(ctx context.Context, _ struct{}) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		if executions.Add(1) < 3 {
			return "", errors.New("transient failure")
		}
		return "ok", nil
	},
		WithRetryPolicy[struct{}, string](retry.Fixed(3, time.Millisecond)),
	)
	wf := DefineWorkflow("activity_info_retry_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return act.Execute(ctx, in)
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.Equal(t, "ok", waitForOutput[string](t, app, instanceID))
	require.Len(t, infos, 3)

	got := []ActivityInfo{nextActivityInfo(t, infos), nextActivityInfo(t, infos), nextActivityInfo(t, infos)}
	requireSameActivityInfoKey(t, got)
	for i, info := range got {
		require.Equal(t, i+1, info.Attempt)
		require.Equal(t, "activity_info_retry:1", info.ActivityID)
		require.Equal(t, instanceID, info.InstanceID)
		require.Equal(t, wf.Name(), info.WorkflowName)
		require.False(t, info.Compensation)
	}
}

func TestActivityInfoIdempotencyKeySameWhenRunIsLost(t *testing.T) {
	app, cleanup := createTestApp(t, WithWorkflowResumptionInterval(20*time.Millisecond))
	defer cleanup()
	databaseURL := app.config.databaseURL

	infos := make(chan ActivityInfo, 2)
	var executions atomic.Int32
	act := DefineActivity("activity_info_lost_run", func(ctx context.Context, _ struct{}) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		if executions.Add(1) == 1 {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "ok", nil
	}, WithTransactional[struct{}, string](false))
	wf := DefineWorkflow("activity_info_lost_run_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return act.Execute(ctx, in)
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	first := nextActivityInfo(t, infos)
	require.NoError(t, app.Shutdown(ctx))

	app2 := NewApp(
		WithDatabase(databaseURL),
		WithAutoMigrate(false),
		WithWorkflowResumptionInterval(20*time.Millisecond),
	)
	RegisterWorkflow(app2, wf)
	require.NoError(t, app2.Start(ctx))
	defer func() { _ = app2.Shutdown(ctx) }()

	requireStatus(t, app2, instanceID, storage.StatusCompleted)
	second := nextActivityInfo(t, infos)
	require.NotEmpty(t, first.IdempotencyKey)
	require.Equal(t, first.IdempotencyKey, second.IdempotencyKey)
	require.Equal(t, first.ActivityID, second.ActivityID)
	require.Equal(t, 1, first.Attempt)
	require.Equal(t, 1, second.Attempt, "the new execution counts its attempts from 1 again")
}

func TestActivityInfoIdempotencyKeyDistinguishesCallsAndInstances(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 4)
	act := DefineActivity("activity_info_repeat", func(ctx context.Context, _ string) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		return "ok", nil
	}, WithTransactional[string, string](false))
	wf := DefineWorkflow("activity_info_repeat_workflow", func(ctx *WorkflowContext, _ string) (string, error) {
		if _, err := act.Execute(ctx, "first"); err != nil {
			return "", err
		}
		if _, err := act.Execute(ctx, "second"); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	firstID, err := StartWorkflow(ctx, app, wf, "one")
	require.NoError(t, err)
	secondID, err := StartWorkflow(ctx, app, wf, "two")
	require.NoError(t, err)
	require.Equal(t, "done", waitForOutput[string](t, app, firstID))
	require.Equal(t, "done", waitForOutput[string](t, app, secondID))
	require.Len(t, infos, 4)

	keys := make(map[string]map[string]string)
	for range 4 {
		info := nextActivityInfo(t, infos)
		if keys[info.InstanceID] == nil {
			keys[info.InstanceID] = make(map[string]string)
		}
		keys[info.InstanceID][info.ActivityID] = info.IdempotencyKey
		require.NotEmpty(t, info.IdempotencyKey)
	}
	for _, instanceID := range []string{firstID, secondID} {
		require.Contains(t, keys, instanceID)
		require.NotEqual(t, keys[instanceID]["activity_info_repeat:1"], keys[instanceID]["activity_info_repeat:2"],
			"two calls of one activity in one run need different keys")
	}
	require.NotEqual(t, keys[firstID]["activity_info_repeat:1"], keys[secondID]["activity_info_repeat:1"],
		"the same call in two instances needs different keys")
}

func TestActivityInfoIdempotencyKeyChangesAfterRecur(t *testing.T) {
	app, cleanup := createTestApp(t, WithWorkflowResumptionInterval(20*time.Millisecond))
	defer cleanup()

	type iteration struct {
		N int `json:"n"`
	}
	infos := make(chan ActivityInfo, 2)
	act := DefineActivity("activity_info_recur", func(ctx context.Context, n int) (int, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return 0, errors.New("activity info missing")
		}
		infos <- info
		return n, nil
	}, WithTransactional[int, int](false))
	wf := DefineWorkflow("activity_info_recur_workflow", func(ctx *WorkflowContext, in iteration) (string, error) {
		if _, err := act.Execute(ctx, in.N); err != nil {
			return "", err
		}
		if in.N == 0 {
			_, err := Recur(ctx, iteration{N: 1})
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, iteration{})
	require.NoError(t, err)
	require.Equal(t, "done", waitForOutput[string](t, app, instanceID))
	require.Len(t, infos, 2)

	first := nextActivityInfo(t, infos)
	second := nextActivityInfo(t, infos)
	require.Equal(t, first.ActivityID, second.ActivityID)
	require.Equal(t, "activity_info_recur:1", first.ActivityID)
	require.NotEmpty(t, first.IdempotencyKey)
	require.NotEqual(t, first.IdempotencyKey, second.IdempotencyKey)

	history, _, err := app.Storage().GetHistoryPaginated(ctx, instanceID, 0, 10)
	require.NoError(t, err)
	var recurRowID int64
	for _, event := range history {
		if event.ActivityID == "recur" {
			recurRowID = event.ID
			break
		}
	}
	require.NotZero(t, recurRowID)
	require.Equal(t, activityIdempotencyKey(instanceID, 0, first.ActivityID), first.IdempotencyKey)
	require.Equal(t, activityIdempotencyKey(instanceID, recurRowID, second.ActivityID), second.IdempotencyKey)
}

func TestActivityInfoNestedActivitySeesOuterCall(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 2)
	inner := DefineActivity("activity_info_nested_inner", func(ctx context.Context, s string) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		return s, nil
	}, WithTransactional[string, string](false))
	outer := DefineActivity("activity_info_nested_outer", func(ctx context.Context, s string) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		return inner.Execute(GetWorkflowContext(ctx), s)
	}, WithTransactional[string, string](false))
	wf := DefineWorkflow("activity_info_nested_workflow", func(ctx *WorkflowContext, in string) (string, error) {
		return outer.Execute(ctx, in)
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, "x")
	require.NoError(t, err)
	require.Equal(t, "x", waitForOutput[string](t, app, instanceID))
	require.Len(t, infos, 2)

	outerInfo := nextActivityInfo(t, infos)
	innerInfo := nextActivityInfo(t, infos)
	require.Equal(t, "activity_info_nested_outer:1", outerInfo.ActivityID)
	require.Equal(t, outerInfo.ActivityID, innerInfo.ActivityID)
	require.Equal(t, outerInfo.IdempotencyKey, innerInfo.IdempotencyKey)
}

func TestActivityInfoCompensation(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 2)
	act := DefineActivity("activity_info_compensated",
		func(ctx context.Context, s string) (string, error) {
			info, ok := GetActivityInfo(ctx)
			if !ok {
				return "", errors.New("activity info missing")
			}
			infos <- info
			return s, nil
		},
		WithTransactional[string, string](false),
		WithCompensation[string, string](func(ctx context.Context, _ string) error {
			info, ok := GetActivityInfo(ctx)
			if !ok {
				return errors.New("activity info missing")
			}
			infos <- info
			return nil
		}),
	)
	wf := DefineWorkflow("activity_info_compensation_workflow", func(ctx *WorkflowContext, in string) (string, error) {
		if _, err := act.Execute(ctx, in); err != nil {
			return "", err
		}
		return "", errors.New("fail so the compensation runs")
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, "x")
	require.NoError(t, err)
	requireStatus(t, app, instanceID, storage.StatusFailed)
	require.Len(t, infos, 2)

	activityInfo := nextActivityInfo(t, infos)
	compensationInfo := nextActivityInfo(t, infos)
	require.False(t, activityInfo.Compensation)
	require.True(t, compensationInfo.Compensation)
	require.Equal(t, activityInfo.ActivityID, compensationInfo.ActivityID)
	require.Equal(t, "activity_info_compensated:1", compensationInfo.ActivityID)
	require.Equal(t, 1, compensationInfo.Attempt)
	require.Equal(t, wf.Name(), compensationInfo.WorkflowName)
	require.NotEqual(t, activityInfo.IdempotencyKey, compensationInfo.IdempotencyKey)
}

func TestGetActivityInfoOutsideActivityIsFalse(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	wf := DefineWorkflow("activity_info_outside_workflow", func(ctx *WorkflowContext, _ struct{}) (bool, error) {
		_, ok := GetActivityInfo(ctx.Context())
		return ok, nil
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.False(t, waitForOutput[bool](t, app, instanceID))

	_, ok := GetActivityInfo(context.Background())
	require.False(t, ok)
}

func TestActivityInfoConcurrentExplicitActivitiesSeeOwnInfo(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 2)
	act := DefineActivity("activity_info_concurrent", func(ctx context.Context, s string) (string, error) {
		info, ok := GetActivityInfo(ctx)
		if !ok {
			return "", errors.New("activity info missing")
		}
		infos <- info
		return s, nil
	}, WithTransactional[string, string](false))
	wf := DefineWorkflow("activity_info_concurrent_workflow", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, id := range []string{"manual-a", "manual-b"} {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				_, err := act.Execute(ctx, id, WithActivityID(id))
				errs <- err
			}(id)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				return "", fmt.Errorf("concurrent activity: %w", err)
			}
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	instanceID, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.Equal(t, "done", waitForOutput[string](t, app, instanceID))
	require.Len(t, infos, 2)

	byID := make(map[string]ActivityInfo)
	for range 2 {
		info := nextActivityInfo(t, infos)
		byID[info.ActivityID] = info
	}
	require.Contains(t, byID, "manual-a")
	require.Contains(t, byID, "manual-b")
	require.NotEqual(t, byID["manual-a"].IdempotencyKey, byID["manual-b"].IdempotencyKey)
}

func TestActivityInfoCompensationOnCancel(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()

	infos := make(chan ActivityInfo, 1)
	act := DefineActivity("activity_info_cancel_compensated",
		func(_ context.Context, s string) (string, error) { return s, nil },
		WithCompensation[string, string](func(ctx context.Context, _ string) error {
			info, ok := GetActivityInfo(ctx)
			if !ok {
				return errors.New("activity info missing")
			}
			infos <- info
			return nil
		}),
	)
	RegisterActivity(act)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	const instanceID = "activity-info-cancel-instance"
	now := time.Now()
	require.NoError(t, app.Storage().CreateInstance(ctx, &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: "activity_info_cancel_workflow",
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}))
	require.NoError(t, app.Storage().AddCompensation(ctx, &storage.CompensationEntry{
		InstanceID:   instanceID,
		ActivityID:   "activity_info_cancel_compensated:1",
		ActivityName: act.Name(),
		Args:         []byte(`"x"`),
	}))

	require.NoError(t, CancelWorkflow(ctx, app, instanceID, "test cancel"))
	info := nextActivityInfo(t, infos)
	require.True(t, info.Compensation)
	require.Equal(t, instanceID, info.InstanceID)
	require.Equal(t, "activity_info_cancel_workflow", info.WorkflowName)
	require.Equal(t, "activity_info_cancel_compensated:1", info.ActivityID)
	require.Equal(t, 1, info.Attempt)
	require.NotEmpty(t, info.IdempotencyKey)
}
