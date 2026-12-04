package romancy

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

func newShutdownDrainTestApp(t *testing.T, opts ...Option) (*App, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "shutdown-drain.db")
	store, err := storage.NewSQLiteStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))
	require.NoError(t, store.Close())

	allOpts := make([]Option, 0, 2+len(opts))
	allOpts = append(allOpts, WithDatabase(dbPath), WithAutoMigrate(false))
	allOpts = append(allOpts, opts...)
	return NewApp(allOpts...), dbPath
}

func openShutdownDrainTestStorage(t *testing.T, dbPath string) *storage.SQLiteStorage {
	t.Helper()
	store, err := storage.NewSQLiteStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func waitForClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitForShutdown(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(4 * time.Second):
		t.Fatal("Shutdown did not return")
		return nil
	}
}

func findHistoryEvent(t *testing.T, store storage.Storage, instanceID, activityID string, eventType storage.HistoryEventType) *storage.HistoryEvent {
	t.Helper()
	events, _, err := store.GetHistoryPaginated(context.Background(), instanceID, 0, 100)
	require.NoError(t, err)
	for _, event := range events {
		if event.ActivityID == activityID && event.EventType == eventType {
			return event
		}
	}
	return nil
}

func requireRunningUnlocked(t *testing.T, store storage.Storage, instanceID string) {
	t.Helper()
	instance, err := store.GetInstance(context.Background(), instanceID)
	require.NoError(t, err)
	require.NotNil(t, instance)
	require.Equal(t, storage.StatusRunning, instance.Status)
	require.Empty(t, instance.LockedBy)
}

func TestShutdownDrainLetsActivityFinishAndStopsBeforeNextActivity(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(5*time.Second),
		WithShutdownTimeout(5*time.Second),
	)

	releaseA := make(chan struct{})
	aStarted := make(chan struct{})
	stopClosed := make(chan struct{})
	var releaseOnce, startedOnce, stopOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	activityA := DefineActivity("drain_finish_a", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(aStarted) })
		go func() {
			ch := StopRequested(ctx)
			if ch == nil {
				return
			}
			<-ch
			stopOnce.Do(func() { close(stopClosed) })
		}()
		<-releaseA
		return "a", nil
	})
	var bCalls atomic.Int32
	activityB := DefineActivity("drain_finish_b", func(ctx context.Context, in struct{}) (string, error) {
		bCalls.Add(1)
		return "b", nil
	})
	workflow := DefineWorkflow("drain_finish_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		if _, err := activityA.Execute(ctx, in); err != nil {
			return "", err
		}
		if _, err := activityB.Execute(ctx, in); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, aStarted, "activity A to start")

	shutdownStarted := time.Now()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	waitForClosed(t, stopClosed, "StopRequested to close")
	release()

	require.NoError(t, waitForShutdown(t, shutdownDone))
	require.Less(t, time.Since(shutdownStarted), 2*time.Second, "Shutdown used the whole drain")
	require.Zero(t, bCalls.Load(), "activity B ran during the drain")

	store := openShutdownDrainTestStorage(t, dbPath)
	require.NotNil(t, findHistoryEvent(t, store, instanceID, "drain_finish_a:1", storage.HistoryActivityCompleted),
		"activity A's result was not recorded")
	requireRunningUnlocked(t, store, instanceID)
}

func TestShutdownDrainTimeoutCancelsActivity(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(300*time.Millisecond),
		WithShutdownTimeout(5*time.Second),
	)

	started := make(chan struct{})
	var startedOnce sync.Once
	activity := DefineActivity("drain_timeout_activity", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		return "", ctx.Err()
	})
	workflow := DefineWorkflow("drain_timeout_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return activity.Execute(ctx, in)
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, started, "the activity to start")

	shutdownStarted := time.Now()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	require.NoError(t, waitForShutdown(t, shutdownDone))
	elapsed := time.Since(shutdownStarted)
	require.GreaterOrEqual(t, elapsed, 250*time.Millisecond, "Shutdown did not wait for the drain")
	require.Less(t, elapsed, 2*time.Second, "Shutdown outlasted the drain by too much")

	store := openShutdownDrainTestStorage(t, dbPath)
	require.Nil(t, findHistoryEvent(t, store, instanceID, "drain_timeout_activity:1", storage.HistoryActivityCompleted),
		"the cancelled activity was recorded as completed")
	requireRunningUnlocked(t, store, instanceID)
}

func TestStopRequested(t *testing.T) {
	require.Nil(t, StopRequested(context.Background()))

	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(2*time.Second),
		WithShutdownTimeout(3*time.Second),
	)

	started := make(chan struct{})
	var startedOnce sync.Once
	activity := DefineActivity("stop_requested_activity", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(started) })
		<-StopRequested(ctx)
		return "stopped", nil
	})
	workflow := DefineWorkflow("stop_requested_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return activity.Execute(ctx, in)
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, started, "the activity to start")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	require.NoError(t, waitForShutdown(t, shutdownDone))

	store := openShutdownDrainTestStorage(t, dbPath)
	event := findHistoryEvent(t, store, instanceID, "stop_requested_activity:1", storage.HistoryActivityCompleted)
	require.NotNil(t, event, "the activity result was not recorded")
	require.JSONEq(t, `"stopped"`, string(event.EventData))
}

func TestShutdownDrainStartsNoRuns(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(3*time.Second),
		WithShutdownTimeout(5*time.Second),
		WithWorkflowResumptionInterval(50*time.Millisecond),
		WithMaxWorkflowResumptionInterval(50*time.Millisecond),
	)

	releaseA := make(chan struct{})
	activityStarted := make(chan struct{})
	stopClosed := make(chan struct{})
	var releaseOnce, startedOnce, stopOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	blockingActivity := DefineActivity("drain_no_runs_block", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(activityStarted) })
		go func() {
			ch := StopRequested(ctx)
			if ch == nil {
				return
			}
			<-ch
			stopOnce.Do(func() { close(stopClosed) })
		}()
		<-releaseA
		return "held", nil
	})
	holder := DefineWorkflow("drain_no_runs_holder", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return blockingActivity.Execute(ctx, in)
	})
	var neverRan atomic.Bool
	never := DefineWorkflow("drain_never_started", func(ctx *WorkflowContext, in struct{}) (struct{}, error) {
		neverRan.Store(true)
		return struct{}{}, nil
	})
	RegisterWorkflow(app, holder)
	RegisterWorkflow(app, never)
	require.NoError(t, app.Start(context.Background()))

	_, err := StartWorkflow(context.Background(), app, holder, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, activityStarted, "the holding activity to start")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	waitForClosed(t, stopClosed, "StopRequested to close")

	now := time.Now()
	resumableID := "drain-resumable-instance"
	require.NoError(t, app.Storage().CreateInstance(context.Background(), &storage.WorkflowInstance{
		InstanceID:   resumableID,
		WorkflowName: never.Name(),
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}))
	app.WakeResumption()

	startedID, err := StartWorkflow(context.Background(), app, never, struct{}{})
	require.NoError(t, err)
	require.NotEmpty(t, startedID)

	// A worker that wrongly starts either run does so at once: StartWorkflow
	// directly, or the resumption loop through the wake above.
	time.Sleep(250 * time.Millisecond)
	release()
	require.NoError(t, waitForShutdown(t, shutdownDone))
	require.False(t, neverRan.Load(), "a workflow started during the drain")

	store := openShutdownDrainTestStorage(t, dbPath)
	requireRunningUnlocked(t, store, resumableID)
	requireRunningUnlocked(t, store, startedID)
}

func TestShutdownDrainCanSuspendIntoSleep(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(3*time.Second),
		WithShutdownTimeout(5*time.Second),
	)

	releaseA := make(chan struct{})
	activityStarted := make(chan struct{})
	stopClosed := make(chan struct{})
	var releaseOnce, startedOnce, stopOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	t.Cleanup(release)

	activity := DefineActivity("drain_sleep_activity", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(activityStarted) })
		go func() {
			ch := StopRequested(ctx)
			if ch == nil {
				return
			}
			<-ch
			stopOnce.Do(func() { close(stopClosed) })
		}()
		<-releaseA
		return "a", nil
	})
	workflow := DefineWorkflow("drain_sleep_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		if _, err := activity.Execute(ctx, in); err != nil {
			return "", err
		}
		if err := Sleep(ctx, time.Hour); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, activityStarted, "the activity to start")

	shutdownStarted := time.Now()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	waitForClosed(t, stopClosed, "StopRequested to close")
	release()

	require.NoError(t, waitForShutdown(t, shutdownDone))
	require.Less(t, time.Since(shutdownStarted), 2*time.Second, "Shutdown did not return promptly after the wait was registered")

	store := openShutdownDrainTestStorage(t, dbPath)
	require.NotNil(t, findHistoryEvent(t, store, instanceID, "drain_sleep_activity:1", storage.HistoryActivityCompleted),
		"the activity result was not recorded")
	instance, err := store.GetInstance(context.Background(), instanceID)
	require.NoError(t, err)
	require.NotNil(t, instance)
	require.Equal(t, storage.StatusWaitingForTimer, instance.Status)
	require.Empty(t, instance.LockedBy)
	var timers int
	require.NoError(t, store.DB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM workflow_timer_subscriptions WHERE instance_id = ?`, instanceID).Scan(&timers))
	require.Equal(t, 1, timers, "the timer wait was not registered")
}

func TestShutdownWithoutDrainCancelsActivityAtOnce(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t, WithShutdownTimeout(2*time.Second))

	started := make(chan struct{})
	cancelled := make(chan struct{})
	var startedOnce, cancelledOnce sync.Once
	activity := DefineActivity("no_drain_activity", func(ctx context.Context, in struct{}) (string, error) {
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		cancelledOnce.Do(func() { close(cancelled) })
		return "", ctx.Err()
	})
	workflow := DefineWorkflow("no_drain_workflow", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return activity.Execute(ctx, in)
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, struct{}{})
	require.NoError(t, err)
	waitForClosed(t, started, "the activity to start")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	select {
	case <-cancelled:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("the activity was not cancelled at once without a drain")
	}
	require.NoError(t, waitForShutdown(t, shutdownDone))

	store := openShutdownDrainTestStorage(t, dbPath)
	require.Nil(t, findHistoryEvent(t, store, instanceID, "no_drain_activity:1", storage.HistoryActivityCompleted),
		"the cancelled activity was recorded as completed")
	requireRunningUnlocked(t, store, instanceID)
}

// A run that ends normally during the drain still gets its after-run work: a
// run that recurs is set running at once, so another worker can continue it
// without waiting for the recur check.
func TestShutdownDrainRestartsARecurredInstanceAtOnce(t *testing.T) {
	app, dbPath := newShutdownDrainTestApp(t,
		WithShutdownDrainTimeout(3*time.Second),
		WithShutdownTimeout(5*time.Second),
		WithRecurCheckInterval(time.Hour),
	)

	release := make(chan struct{})
	started := make(chan struct{})
	var releaseOnce, startedOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	block := DefineActivity("drain_recur_block", func(ctx context.Context, n int) (int, error) {
		startedOnce.Do(func() { close(started) })
		<-release
		return n, nil
	})
	workflow := DefineWorkflow("drain_recur_workflow", func(ctx *WorkflowContext, n int) (int, error) {
		if _, err := block.Execute(ctx, n); err != nil {
			return 0, err
		}
		if n == 0 {
			return Recur(ctx, n+1)
		}
		return n, nil
	})
	RegisterWorkflow(app, workflow)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, workflow, 0)
	require.NoError(t, err)
	waitForClosed(t, started, "the activity to start")

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- app.Shutdown(context.Background()) }()
	require.Eventually(t, app.isStopping, 3*time.Second, 5*time.Millisecond)
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, waitForShutdown(t, shutdownDone))

	store := openShutdownDrainTestStorage(t, dbPath)
	requireRunningUnlocked(t, store, instanceID)
}

// An App started again after Shutdown runs workflows, and shuts down again.
func TestAppStartedAgainAfterShutdownRunsWorkflows(t *testing.T) {
	app, _ := newShutdownDrainTestApp(t, WithShutdownTimeout(5*time.Second))
	workflow := DefineWorkflow("restart_after_shutdown", func(ctx *WorkflowContext, n int) (int, error) {
		return n + 1, nil
	})
	RegisterWorkflow(app, workflow)

	for round := 1; round <= 2; round++ {
		require.NoError(t, app.Start(context.Background()), "start %d", round)
		instanceID, err := StartWorkflow(context.Background(), app, workflow, round)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			instance, err := app.GetInstance(context.Background(), instanceID)
			return err == nil && instance != nil && instance.Status == storage.StatusCompleted
		}, 5*time.Second, 10*time.Millisecond, "the workflow of round %d did not complete", round)
		require.NoError(t, app.Shutdown(context.Background()), "shutdown %d", round)
	}
}
