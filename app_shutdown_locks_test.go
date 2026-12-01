package romancy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// A batch claim that the shutdown's cancel cuts short can have committed.
// The claim runs apart from the app's cancel, so the app sees what it
// claimed and hands it back instead of leaving it leased for the lease.
func TestResumptionClaimAtShutdownIsHandedBack(t *testing.T) {
	store, err := storage.NewSQLiteStorage(filepath.Join(t.TempDir(), "claim.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))

	app := NewApp(WithWorkerID("worker-1"))
	RegisterWorkflow(app, DefineWorkflow("claim_at_shutdown",
		func(ctx *WorkflowContext, _ struct{}) (struct{}, error) { return struct{}{}, nil }))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.ctx = ctx
	app.storage = &cancelAfterClaimStorage{Storage: store, cancel: cancel}

	require.NoError(t, store.CreateInstance(context.Background(), &storage.WorkflowInstance{
		InstanceID:   "claimed-at-shutdown",
		WorkflowName: "claim_at_shutdown",
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
	}))

	_, _, _ = app.resumeResumableWorkflows()

	got, err := store.GetInstance(context.Background(), "claimed-at-shutdown")
	require.NoError(t, err)
	require.Empty(t, got.LockedBy, "the claim made as the app shut down kept the instance leased")
	require.Equal(t, storage.StatusRunning, got.Status)
}

// cancelAfterClaimStorage commits the claim and then cancels the app, as a
// shutdown that arrives while the claim's statement finishes does. A driver
// then reports the cancel although the claim committed.
type cancelAfterClaimStorage struct {
	storage.Storage
	cancel context.CancelFunc
}

func (s *cancelAfterClaimStorage) ClaimResumableWorkflows(ctx context.Context, workerID string, versions []storage.WorkflowVersion, leaseSec, limit int) ([]*storage.ResumableWorkflow, error) {
	claimed, err := s.Storage.ClaimResumableWorkflows(context.WithoutCancel(ctx), workerID, versions, leaseSec, limit)
	s.cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return claimed, err
}

// A run that ends with an error can leave its instance ready to claim. The
// app holds such an instance back from every worker's claims for the poll
// interval, leaves a failed instance alone, and hands a hold back at once on
// shutdown.
func TestHoldBackRetryKeepsClaimsOffForAnInterval(t *testing.T) {
	store, err := storage.NewSQLiteStorage(filepath.Join(t.TempDir(), "hold.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))

	const interval = 300 * time.Millisecond
	app := NewApp(WithWorkerID("worker-1"), WithWorkflowResumptionInterval(interval))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.ctx = ctx
	app.storage = store

	for _, inst := range []*storage.WorkflowInstance{
		{InstanceID: "aborted", WorkflowName: "held_back", Status: storage.StatusRunning},
		{InstanceID: "at-shutdown", WorkflowName: "held_back", Status: storage.StatusRunning},
		{InstanceID: "failed", WorkflowName: "held_back", Status: storage.StatusFailed},
	} {
		inst.InputData = []byte(`{}`)
		require.NoError(t, store.CreateInstance(context.Background(), inst))
	}
	locked := func(id string) bool {
		got, err := store.GetInstance(context.Background(), id)
		require.NoError(t, err)
		return got.LockedBy != ""
	}

	require.False(t, app.holdBackRetry(ctx, "failed"))
	require.False(t, locked("failed"))

	require.True(t, app.holdBackRetry(ctx, "aborted"))
	versions := []storage.WorkflowVersion{{Name: "held_back"}}
	claimed, err := store.ClaimResumableWorkflows(context.Background(), "worker-2#1", versions, 300, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, "at-shutdown", claimed[0].InstanceID, "another worker claimed the held-back instance")
	require.NoError(t, store.ReleaseLock(context.Background(), "at-shutdown", "worker-2#1"))
	require.Eventually(t, func() bool { return !locked("aborted") }, 3*interval, 10*time.Millisecond,
		"the hold outlasted the interval")

	require.True(t, app.holdBackRetry(ctx, "at-shutdown"))
	cancel()
	app.wg.Wait()
	require.False(t, locked("at-shutdown"), "the hold outlived the shutdown")
}
