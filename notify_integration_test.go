//go:build integration

package romancy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// A message that another process stores on PostgreSQL reaches a subscriber
// waiting here through LISTEN/NOTIFY, with the sweeps an hour apart.
func TestIntegration_ChannelMessageNotifyAcrossProcesses(t *testing.T) {
	app, cleanup := createTestAppWithPostgres(t,
		WithWorkflowResumptionInterval(20*time.Millisecond),
		WithMessageCheckInterval(time.Hour),
		WithStaleLockInterval(time.Hour),
	)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("it_notify_channel_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "it-notify-orders", ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "it-notify-orders")
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(ctx))

	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	// The other process: a storage of its own that sends notifications, and
	// no App to deliver what it stores.
	other, err := storage.NewPostgresStorage(app.config.databaseURL)
	require.NoError(t, err)
	defer func() { _ = other.Close() }()
	other.SetNotifyEnabled(true)
	_, err = other.PublishToChannel(ctx, "it-notify-orders", []byte(`"hello"`), nil)
	require.NoError(t, err)

	requireStatusWithin(t, app, id, storage.StatusCompleted, 5*time.Second)
	res, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "hello", res.Output)
}
