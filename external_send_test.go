package romancy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

type externalApproval struct {
	Approved bool   `json:"approved"`
	Note     string `json:"note"`
}

func TestSendToWorkflow_DirectStruct(t *testing.T) {
	wf := DefineWorkflow("external_send_direct_struct", func(ctx *WorkflowContext, _ struct{}) (externalApproval, error) {
		if err := Subscribe(ctx, "approval", ModeDirect); err != nil {
			return externalApproval{}, err
		}
		msg, err := Receive[externalApproval](ctx, "approval")
		if err != nil {
			return externalApproval{}, err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	want := externalApproval{Approved: true, Note: "lgtm"}
	require.NoError(t, SendToWorkflow(ctx, app, id, "approval", want))

	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[externalApproval](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, want, result.Output)
}

func TestSendToWorkflow_DirectBytes(t *testing.T) {
	wf := DefineWorkflow("external_send_direct_bytes", func(ctx *WorkflowContext, _ struct{}) ([]byte, error) {
		if err := Subscribe(ctx, "approval", ModeDirect); err != nil {
			return nil, err
		}
		msg, err := Receive[[]byte](ctx, "approval")
		if err != nil {
			return nil, err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	want := []byte{0xff, 0x00, 'a', 'b', 'c'}
	require.NoError(t, SendToWorkflow(ctx, app, id, "approval", want))

	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[[]byte](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, want, result.Output)
}

func TestSendToWorkflow_WaitEvent(t *testing.T) {
	wf := DefineWorkflow("external_send_wait_event", func(ctx *WorkflowContext, _ struct{}) (externalApproval, error) {
		event, err := WaitEvent[externalApproval](ctx, "approval")
		if err != nil {
			return externalApproval{}, err
		}
		return event.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	want := externalApproval{Approved: true, Note: "event"}
	require.NoError(t, SendToWorkflow(ctx, app, id, "approval", want))

	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[externalApproval](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, want, result.Output)
}

func TestSendToWorkflow_MessageBeforeSubscribe(t *testing.T) {
	wf := DefineWorkflow("external_send_before_subscribe", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if _, err := WaitEvent[string](ctx, "gate.external"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "approval", ModeDirect); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "approval")
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	// The direct channel is a mailbox: although the workflow subscribes to
	// approval only after the gate, the message sent now is still received.
	require.NoError(t, SendToWorkflow(ctx, app, id, "approval", "sent early"))
	require.NoError(t, SendToWorkflow(ctx, app, id, "gate.external", "open"))

	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "sent early", result.Output)
}

func TestPublishToChannel_Broadcast(t *testing.T) {
	wf := DefineWorkflow("external_publish_broadcast", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "news", ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "news")
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id1, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	id2, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id1, storage.StatusWaitingForMessage)
	requireStatus(t, app, id2, storage.StatusWaitingForMessage)

	require.NoError(t, PublishToChannel(ctx, app, "news", "hello all"))

	for _, id := range []string{id1, id2} {
		requireStatus(t, app, id, storage.StatusCompleted)
		result, err := GetWorkflowResult[string](ctx, app, id)
		require.NoError(t, err)
		require.Equal(t, "hello all", result.Output)
	}
}

func TestPublishToChannel_CompetingExactlyOne(t *testing.T) {
	wf := DefineWorkflow("external_publish_competing", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "jobs", ModeCompeting); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "jobs", WithReceiveTimeout(200*time.Millisecond))
		if err != nil {
			var timeoutErr *ChannelMessageTimeoutError
			if errors.As(err, &timeoutErr) {
				return "timeout", nil
			}
			return "", err
		}
		return "received:" + msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) },
		WithEventTimeoutInterval(20*time.Millisecond), WithMessageCheckInterval(20*time.Millisecond))
	ctx := context.Background()
	id1, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	id2, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id1, storage.StatusWaitingForMessage)
	requireStatus(t, app, id2, storage.StatusWaitingForMessage)

	require.NoError(t, PublishToChannel(ctx, app, "jobs", "job-1"))

	outcomes := make(map[string]string, 2)
	for _, id := range []string{id1, id2} {
		requireStatus(t, app, id, storage.StatusCompleted)
		result, err := GetWorkflowResult[string](ctx, app, id)
		require.NoError(t, err)
		outcomes[id] = result.Output
	}
	require.ElementsMatch(t, []string{"received:job-1", "timeout"}, []string{outcomes[id1], outcomes[id2]})
}

func TestSendToWorkflow_ErrorsStoreNothing(t *testing.T) {
	immediate := DefineWorkflow("external_send_immediate", func(ctx *WorkflowContext, input string) (string, error) {
		if input == "fail" {
			return "", fmt.Errorf("boom")
		}
		return input, nil
	})
	waiting := DefineWorkflow("external_send_cancel_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		_, err := WaitEvent[string](ctx, "never.external")
		return "", err
	})
	app := startTargetedTestApp(t, func(app *App) {
		RegisterWorkflow(app, immediate)
		RegisterWorkflow(app, waiting)
	})
	ctx := context.Background()

	completedID, err := StartWorkflow(ctx, app, immediate, "done")
	require.NoError(t, err)
	requireStatus(t, app, completedID, storage.StatusCompleted)
	failedID, err := StartWorkflow(ctx, app, immediate, "fail")
	require.NoError(t, err)
	requireStatus(t, app, failedID, storage.StatusFailed)
	cancelledID, err := StartWorkflow(ctx, app, waiting, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, cancelledID, storage.StatusWaitingForMessage)
	require.NoError(t, CancelWorkflow(ctx, app, cancelledID, "test"))
	requireStatus(t, app, cancelledID, storage.StatusCancelled)

	tests := []struct {
		name       string
		instanceID string
		want       error
		notFound   bool
	}{
		{name: "unknown instance", instanceID: "missing.external", notFound: true},
		{name: "completed instance", instanceID: completedID, want: ErrWorkflowAlreadyCompleted},
		{name: "failed instance", instanceID: failedID, want: ErrWorkflowAlreadyFailed},
		{name: "cancelled instance", instanceID: cancelledID, want: ErrWorkflowAlreadyCancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := SendToWorkflow(ctx, app, tt.instanceID, "approval", "x")
			require.Error(t, err)
			if tt.notFound {
				var notFound *WorkflowNotFoundError
				require.ErrorAs(t, err, &notFound)
				require.Equal(t, tt.instanceID, notFound.InstanceID)
			} else {
				require.ErrorIs(t, err, tt.want)
			}
			messages, err := app.Storage().ChannelMessagesAfter(ctx, "approval:"+tt.instanceID, 0)
			require.NoError(t, err)
			require.Empty(t, messages)
		})
	}
}

func TestExternalSend_InvalidArgumentsStoreNothing(t *testing.T) {
	wf := DefineWorkflow("external_send_invalid_args_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		_, err := WaitEvent[string](ctx, "never.invalid.args")
		return "", err
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)

	require.ErrorIs(t, SendToWorkflow(ctx, app, id, "", "x"), ErrInvalidArgument)
	messages, err := app.Storage().ChannelMessagesAfter(ctx, ":"+id, 0)
	require.NoError(t, err)
	require.Empty(t, messages)

	require.ErrorIs(t, SendToWorkflow(ctx, app, "", "approval", "x"), ErrInvalidArgument)
	messages, err = app.Storage().ChannelMessagesAfter(ctx, "approval:", 0)
	require.NoError(t, err)
	require.Empty(t, messages)

	require.ErrorIs(t, PublishToChannel(ctx, app, "", "x"), ErrInvalidArgument)
	messages, err = app.Storage().ChannelMessagesAfter(ctx, "", 0)
	require.NoError(t, err)
	require.Empty(t, messages)
}

func TestExternalSend_AppNotRunning(t *testing.T) {
	app, path := newExternalSendLifecycleApp(t)
	ctx := context.Background()
	inspect, err := storage.NewSQLiteStorage(path)
	require.NoError(t, err)
	defer func() { _ = inspect.Close() }()

	require.ErrorIs(t, SendToWorkflow(ctx, app, "missing", "approval", "x"), ErrAppNotRunning)
	require.ErrorIs(t, PublishToChannel(ctx, app, "news", "x"), ErrAppNotRunning)
	messages, err := inspect.ChannelMessagesAfter(ctx, "approval:missing", 0)
	require.NoError(t, err)
	require.Empty(t, messages)
	messages, err = inspect.ChannelMessagesAfter(ctx, "news", 0)
	require.NoError(t, err)
	require.Empty(t, messages)
}

func TestExternalSend_AppShutDown(t *testing.T) {
	app, path := newExternalSendLifecycleApp(t)
	ctx := context.Background()
	require.NoError(t, app.Start(ctx))
	inspect, err := storage.NewSQLiteStorage(path)
	require.NoError(t, err)
	defer func() { _ = inspect.Close() }()
	require.NoError(t, app.Shutdown(ctx))

	require.ErrorIs(t, SendToWorkflow(ctx, app, "missing", "approval", "x"), ErrAppNotRunning)
	require.ErrorIs(t, PublishToChannel(ctx, app, "news", "x"), ErrAppNotRunning)
	messages, err := inspect.ChannelMessagesAfter(ctx, "approval:missing", 0)
	require.NoError(t, err)
	require.Empty(t, messages)
	messages, err = inspect.ChannelMessagesAfter(ctx, "news", 0)
	require.NoError(t, err)
	require.Empty(t, messages)
}

func TestPublishToChannel_SealedChannel(t *testing.T) {
	tokenCh := make(chan string, 1)
	issuer := DefineWorkflow("external_send_seal_issuer", func(ctx *WorkflowContext, _ struct{}) (bool, error) {
		token, _, err := IssueCapability(ctx, storage.CapabilityKindChannelPub, "orders")
		if err != nil {
			return false, err
		}
		tokenCh <- token
		return true, nil
	})
	receiver := DefineWorkflow("external_send_sealed_receiver", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "orders", ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "orders")
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) {
		RegisterWorkflow(app, issuer)
		RegisterWorkflow(app, receiver)
	})
	ctx := context.Background()
	issuerID, err := StartWorkflow(ctx, app, issuer, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, issuerID, storage.StatusCompleted)
	var token string
	select {
	case token = <-tokenCh:
	case <-time.After(2 * time.Second):
		t.Fatal("the issuer did not return a capability token")
	}

	receiverID, err := StartWorkflow(ctx, app, receiver, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, receiverID, storage.StatusWaitingForMessage)

	require.ErrorIs(t, PublishToChannel(ctx, app, "orders", "secret"), ErrChannelForbidden)
	messages, err := app.Storage().ChannelMessagesAfter(ctx, "orders", 0)
	require.NoError(t, err)
	require.Empty(t, messages)

	require.NoError(t, PublishToChannel(ctx, app, "orders", "secret", WithPublishCapability(token)))
	requireStatus(t, app, receiverID, storage.StatusCompleted)
	result, err := GetWorkflowResult[string](ctx, app, receiverID)
	require.NoError(t, err)
	require.Equal(t, "secret", result.Output)
}

func TestSendToWorkflow_TransactionCommitAndRollback(t *testing.T) {
	wf := DefineWorkflow("external_send_transaction", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "approval", ModeDirect); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "approval")
		if err != nil {
			return "", err
		}
		return msg.Data, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	txCtx, err := app.Storage().BeginTransaction(ctx)
	require.NoError(t, err)
	require.NoError(t, SendToWorkflow(txCtx, app, id, "approval", "rolled back"))
	require.NoError(t, app.Storage().RollbackTransaction(txCtx))
	time.Sleep(150 * time.Millisecond)
	messages, err := app.Storage().ChannelMessagesAfter(ctx, "approval:"+id, 0)
	require.NoError(t, err)
	require.Empty(t, messages)
	instance, err := app.GetInstance(ctx, id)
	require.NoError(t, err)
	require.Equal(t, storage.StatusWaitingForMessage, instance.Status)

	txCtx, err = app.Storage().BeginTransaction(ctx)
	require.NoError(t, err)
	require.NoError(t, SendToWorkflow(txCtx, app, id, "approval", "committed"))
	require.NoError(t, app.Storage().CommitTransaction(txCtx))

	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "committed", result.Output)
}

// newExternalSendLifecycleApp creates an app whose database path stays known,
// so a test can inspect the database even while the app has not opened its
// storage or after Shutdown has closed it.
func newExternalSendLifecycleApp(t *testing.T) (*App, string) {
	t.Helper()
	tmpFile, err := os.CreateTemp("", "romancy-external-send-*.db")
	require.NoError(t, err)
	path := tmpFile.Name()
	require.NoError(t, tmpFile.Close())

	store, err := storage.NewSQLiteStorage(path)
	require.NoError(t, err)
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))
	require.NoError(t, store.Close())

	app := NewApp(WithDatabase(path), WithAutoMigrate(false))
	t.Cleanup(func() {
		_ = app.Shutdown(context.Background())
		_ = os.Remove(path)
	})
	return app, path
}
