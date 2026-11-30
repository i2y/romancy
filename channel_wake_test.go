package romancy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// A message that commits between Receive's own pending check and the wait
// registration makes the registration answer registered=false. The instance
// is left running and unlocked, and the engine's wake makes the resumption
// loop take it at once rather than after the loop's backoff.
func TestReceivePendingAtRegistrationWakesResumption(t *testing.T) {
	app, cleanup := startTimingTestApp(t, WithWorkflowResumptionInterval(time.Hour))
	defer cleanup()
	ctx := context.Background()
	const channel = "wake-registration-race"

	wf := DefineWorkflow("wake_registration_race", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, channel, ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, channel)
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	RegisterWorkflow(app, wf)

	publishErr := make(chan error, 1)
	var once sync.Once
	// The seam is a small engine hook rather than a storage wrapper: it is
	// the last point before the registration, after Receive's own pending
	// check has run, so publishing here deterministically makes the
	// registration transaction see the message and answer registered=false.
	app.engine.SetBeforeChannelWaitRegistrationHook(func(_ context.Context, _ string, channels []string) {
		if len(channels) == 0 || channels[0] != channel {
			return
		}
		once.Do(func() {
			_, err := app.Storage().PublishToChannel(context.Background(), channel, []byte(`"late"`), nil)
			publishErr <- err
		})
	})

	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	select {
	case err := <-publishErr:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("the receive did not reach the wait registration")
	}

	inst := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "late", timingStringOutput(t, inst))
}

// A message stored through the storage directly has no publisher's wake.
// WakeChannelSubscribers is the integration's post-commit wake: it delivers
// the message to the waiting instance and the slow resumption loop resumes it.
func TestWakeChannelSubscribersDeliversStoredMessage(t *testing.T) {
	app, cleanup := startTimingTestApp(t, WithWorkflowResumptionInterval(time.Hour))
	defer cleanup()
	ctx := context.Background()
	const channel = "wake-storage-publish"

	wf := DefineWorkflow("wake_storage_publish", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, channel, ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, channel)
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 2*time.Second), "the workflow did not suspend on its receive")

	_, err = app.Storage().PublishToChannel(ctx, channel, []byte(`"stored"`), nil)
	require.NoError(t, err)
	app.WakeChannelSubscribers(ctx, channel)

	inst := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "stored", timingStringOutput(t, inst))
}
