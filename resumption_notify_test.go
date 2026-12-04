package romancy

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/notify"
	"github.com/i2y/romancy/internal/storage"
)

type resumableNotifyCall struct {
	instanceID   string
	workflowName string
}

type recordingResumableStorage struct {
	storage.Storage

	mu    sync.Mutex
	calls []resumableNotifyCall
}

func (s *recordingResumableStorage) NotifyWorkflowResumable(_ context.Context, instanceID, workflowName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, resumableNotifyCall{instanceID: instanceID, workflowName: workflowName})
}

func (s *recordingResumableStorage) notifyCalls() []resumableNotifyCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]resumableNotifyCall(nil), s.calls...)
}

func TestShutdownNotifiesWorkflowResumableForHandedBackInstance(t *testing.T) {
	app, cleanup := createTestApp(t, WithWorkflowResumptionInterval(time.Hour))
	defer cleanup()

	entered := make(chan struct{})
	var enter sync.Once
	block := DefineActivity("shutdown_notify_block", func(ctx context.Context, _ struct{}) (string, error) {
		enter.Do(func() { close(entered) })
		<-ctx.Done()
		return "", ctx.Err()
	}, WithTransactional[struct{}, string](false))
	blocking := DefineWorkflow("shutdown_notify_blocking", func(ctx *WorkflowContext, in struct{}) (string, error) {
		return block.Execute(ctx, in)
	})
	quick := DefineWorkflow("shutdown_notify_quick", func(_ *WorkflowContext, _ struct{}) (string, error) {
		return "done", nil
	})
	RegisterWorkflow(app, blocking)
	RegisterWorkflow(app, quick)

	ctx := context.Background()
	var recorder *recordingResumableStorage
	app.wrapStorage = func(s storage.Storage) storage.Storage {
		recorder = &recordingResumableStorage{Storage: s}
		return recorder
	}
	require.NoError(t, app.Start(ctx))

	blockingID, err := StartWorkflow(ctx, app, blocking, struct{}{})
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the blocking activity did not start")
	}

	quickID, err := StartWorkflow(ctx, app, quick, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, quickID, storage.StatusCompleted)

	require.NoError(t, app.Shutdown(ctx))

	calls := recorder.notifyCalls()
	require.Len(t, calls, 1)
	require.Equal(t, blockingID, calls[0].instanceID)
	require.Equal(t, blocking.Name(), calls[0].workflowName)
}

func TestWorkflowResumableNotifyWakesClaimLoop(t *testing.T) {
	// The first empty claim waits twice this base plus jitter, long enough
	// that only the notification can start the instance within the test.
	app, cleanup := createTestApp(t, WithWorkflowResumptionInterval(5*time.Second))
	defer cleanup()

	started := make(chan string, 1)
	wf := DefineWorkflow("notify_wake_manual", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		started <- ctx.InstanceID()
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	// Let the loop make its first, empty claim and enter its long wait.
	time.Sleep(100 * time.Millisecond)

	const instanceID = "notify-wake-manual-instance"
	now := time.Now()
	require.NoError(t, app.Storage().CreateInstance(ctx, &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: wf.Name(),
		Status:       storage.StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}))

	payload, err := json.Marshal(notify.WorkflowNotification{InstanceID: instanceID, WorkflowName: wf.Name()})
	require.NoError(t, err)
	app.handleWorkflowResumableNotify(ctx, notify.ChannelWorkflowResumable, string(payload))

	select {
	case got := <-started:
		require.Equal(t, instanceID, got)
	case <-time.After(time.Second):
		t.Fatal("the claim loop did not run the instance after the notification")
	}
}
