package romancy

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/notify"
	"github.com/i2y/romancy/internal/storage"
)

// The payloads are the ones every runtime sends on the shared channels
// (SEMANTICS §1), and the receiver reads them: romancy used to send
// {"channel", "message_id"} and read "channel_name", so its channel
// notifications never delivered anything.
func TestNotifyPayloadsUseTheSharedKeys(t *testing.T) {
	for _, tc := range []struct {
		payload any
		want    string
	}{
		{notify.WorkflowNotification{InstanceID: "i1", WorkflowName: "w"}, `{"wf_id":"i1","wf_name":"w"}`},
		{notify.ChannelMessageNotification{Channel: "orders", MessageID: "m1"}, `{"ch":"orders","msg_id":"m1"}`},
		{notify.OutboxNotification{EventID: "e1", EventType: "order.paid"}, `{"evt_id":"e1","evt_type":"order.paid"}`},
		{notify.TimerNotification{InstanceID: "i1", TimerID: "sleep:1", ExpiresAt: "2026-12-05T01:02:03Z"},
			`{"wf_id":"i1","timer_id":"sleep:1","expires_at":"2026-12-05T01:02:03Z"}`},
	} {
		got, err := json.Marshal(tc.payload)
		require.NoError(t, err)
		require.JSONEq(t, tc.want, string(got))
	}

	// edda and shikibu send the message's UUID, a runtime may send no msg_id.
	for _, payload := range []string{`{"ch":"orders","msg_id":"0b6f0c1e-5d43-4c6b-9f0e-2f6d1b1f7a10"}`, `{"ch":"orders"}`} {
		n, err := notify.ParseChannelMessageNotification(payload)
		require.NoError(t, err)
		require.Equal(t, "orders", n.Channel)
	}
}

// A channel notification makes the subscribers waiting on the channel take
// the message another process stored, without waiting for a sweep.
func TestChannelMessageNotifyDeliversToWaitingSubscribers(t *testing.T) {
	app, cleanup := createTestApp(t,
		WithWorkflowResumptionInterval(20*time.Millisecond),
		WithMessageCheckInterval(time.Hour),
		WithStaleLockInterval(time.Hour),
	)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("notify_channel_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "notify-orders", ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "notify-orders")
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

	// Stored as another process would store it: through the storage, with
	// nobody here told to deliver it.
	_, err = app.Storage().PublishToChannel(ctx, "notify-orders", []byte(`"hello"`), nil)
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	inst, err := app.Storage().GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, storage.StatusWaitingForMessage, inst.Status, "nothing but the notification may deliver the message")

	app.handleChannelMessageNotify(ctx, notify.ChannelChannelMessage, `{"ch":"notify-orders","msg_id":"m1"}`)

	requireStatusWithin(t, app, id, storage.StatusCompleted, 3*time.Second)
	res, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "hello", res.Output)
}

// A timer notification kicks the leader's timer loop when the timer is due
// within the loop's interval, which the loop might otherwise sleep through.
func TestTimerNotifyKicksTheTimerLoopForTimersDueWithinItsInterval(t *testing.T) {
	app := NewApp(WithTimerCheckInterval(10 * time.Second))
	drain := func() bool {
		select {
		case <-app.timerDeadlineWake:
			return true
		default:
			return false
		}
	}
	timerPayload := func(after time.Duration) string {
		payload, err := json.Marshal(notify.TimerNotification{
			InstanceID: "i1", TimerID: "sleep:1", ExpiresAt: time.Now().Add(after).UTC().Format(time.RFC3339Nano),
		})
		require.NoError(t, err)
		return string(payload)
	}
	ctx := context.Background()

	app.handleTimerExpiredNotify(ctx, notify.ChannelTimerExpired, timerPayload(2*time.Second))
	require.True(t, drain(), "a timer due within the interval kicks the loop")

	app.handleTimerExpiredNotify(ctx, notify.ChannelTimerExpired, timerPayload(time.Minute))
	require.False(t, drain(), "the loop reads a timer due after its interval in time")

	app.handleTimerExpiredNotify(ctx, notify.ChannelTimerExpired, `{"wf_id":"i1"}`)
	require.True(t, drain(), "a notification without a time kicks the loop")
}
