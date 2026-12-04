package romancy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i2y/romancy/internal/storage"
)

const exclusiveWorkerTestWorkflow = "exclusive_worker_test_workflow"

func seedExclusiveWorkerLocks(t *testing.T) (dbPath, instanceID, instanceHolder string) {
	t.Helper()
	ctx := context.Background()
	dbPath = filepath.Join(t.TempDir(), "exclusive-worker.db")
	store, err := storage.NewSQLiteStorage(dbPath)
	if err != nil {
		t.Fatalf("create storage: %v", err)
	}
	if err := storage.InitializeTestSchema(ctx, store); err != nil {
		_ = store.Close()
		t.Fatalf("initialize schema: %v", err)
	}

	instanceID = "exclusive-worker-instance"
	instanceHolder = storage.NewLockIdentity("m1")
	leaderHolder := storage.NewLockIdentity("m1")
	now := time.Now()
	if err := store.CreateInstance(ctx, &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: exclusiveWorkerTestWorkflow,
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		_ = store.Close()
		t.Fatalf("create instance: %v", err)
	}
	if ok, err := store.TryAcquireLock(ctx, instanceID, instanceHolder, 3600); err != nil || !ok {
		_ = store.Close()
		t.Fatalf("lock instance for an hour: ok=%v err=%v", ok, err)
	}
	if ok, err := store.TryAcquireSystemLock(ctx, "romancy_leader", leaderHolder, 3600); err != nil || !ok {
		_ = store.Close()
		t.Fatalf("hold leader lock for an hour: ok=%v err=%v", ok, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close seed storage: %v", err)
	}
	return dbPath, instanceID, instanceHolder
}

func newExclusiveWorkerTestApp(dbPath string, workerOption Option) *App {
	app := NewApp(
		WithDatabase(dbPath),
		WithAutoMigrate(false),
		workerOption,
		WithLeaderHeartbeatInterval(50*time.Millisecond),
		WithLeaderLeaseDuration(2*time.Second),
		WithWorkflowResumptionInterval(50*time.Millisecond),
	)
	RegisterWorkflow(app, DefineWorkflow(exclusiveWorkerTestWorkflow,
		func(ctx *WorkflowContext, input struct{}) (string, error) {
			return "done", nil
		},
	))
	return app
}

func TestExclusiveWorkerIDReclaimsLocksAtStart(t *testing.T) {
	dbPath, instanceID, _ := seedExclusiveWorkerLocks(t)
	app := newExclusiveWorkerTestApp(dbPath, WithExclusiveWorkerID("m1"))

	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("start app: %v", err)
	}
	defer func() { _ = app.Shutdown(ctx) }()

	if !waitForStatus(t, ctx, app, instanceID, storage.StatusCompleted, 3*time.Second) {
		t.Fatal("workflow did not run to completion within 3 seconds")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for !app.isLeader.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !app.isLeader.Load() {
		t.Fatal("app did not become leader within a few heartbeats")
	}
}

func TestWorkerIDDoesNotReclaimLocksAtStart(t *testing.T) {
	dbPath, instanceID, instanceHolder := seedExclusiveWorkerLocks(t)
	app := newExclusiveWorkerTestApp(dbPath, WithWorkerID("m1"))

	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("start app: %v", err)
	}
	defer func() { _ = app.Shutdown(ctx) }()

	time.Sleep(180 * time.Millisecond)
	if app.isLeader.Load() {
		t.Fatal("app became leader although the leader lock is held for an hour")
	}
	instance, err := app.GetInstance(ctx, instanceID)
	if err != nil {
		t.Fatalf("get instance: %v", err)
	}
	if instance.LockedBy != instanceHolder {
		t.Fatalf("instance lock holder = %q, want %q", instance.LockedBy, instanceHolder)
	}
	if instance.Status != storage.StatusRunning {
		t.Fatalf("instance status = %q, want running", instance.Status)
	}
}

func TestExclusiveWorkerIDRejectsInvalidIDs(t *testing.T) {
	for _, tt := range []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"hash", "a#b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, cleanup := createTestApp(t, WithExclusiveWorkerID(tt.id))
			defer cleanup()
			err := app.Start(context.Background())
			if err == nil || !strings.Contains(err.Error(), "WithExclusiveWorkerID") {
				t.Fatalf("Start with exclusive worker ID %q: err = %v, want the ID rejected", tt.id, err)
			}
		})
	}
}

type failingReleaseStorage struct {
	storage.Storage
	closed *atomic.Bool
}

func (failingReleaseStorage) ReleaseLocksOfWorker(context.Context, string, ...string) (int64, error) {
	return 0, errors.New("release failed")
}

func (s failingReleaseStorage) Close() error {
	s.closed.Store(true)
	return s.Storage.Close()
}

// A Start whose reclaim fails closes the storage it opened, and a later
// Start works.
func TestExclusiveWorkerIDStartFailsCleanlyWhenTheReleaseFails(t *testing.T) {
	dbPath, instanceID, _ := seedExclusiveWorkerLocks(t)
	app := newExclusiveWorkerTestApp(dbPath, WithExclusiveWorkerID("m1"))
	var closed atomic.Bool
	app.wrapStorage = func(s storage.Storage) storage.Storage {
		return failingReleaseStorage{Storage: s, closed: &closed}
	}

	ctx := context.Background()
	err := app.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), "release failed") {
		t.Fatalf("Start: err = %v, want the release error", err)
	}
	if !closed.Load() || app.storage != nil {
		t.Fatalf("after the failed Start: storage closed = %v, storage = %v", closed.Load(), app.storage)
	}

	app.wrapStorage = nil
	if err := app.Start(ctx); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	defer func() { _ = app.Shutdown(ctx) }()
	if !waitForStatus(t, ctx, app, instanceID, storage.StatusCompleted, 3*time.Second) {
		t.Fatal("workflow did not run to completion within 3 seconds")
	}
}
