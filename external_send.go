package romancy

import (
	"context"
	"fmt"

	"github.com/i2y/romancy/internal/storage"
)

// SendToWorkflow sends data from outside workflows to a workflow instance: the message goes to the
// instance's direct channel "{channel}:{instanceID}", as SendTo does from workflow code. The
// instance receives it with Receive on channel after Subscribe(ctx, channel, ModeDirect), or with
// WaitEvent(ctx, channel). It returns once the message is stored; the delivery to a waiting
// instance follows right after.
func SendToWorkflow[T any](ctx context.Context, app *App, instanceID, channel string, data T, opts ...PublishOption) error {
	return sendExternal(ctx, app, instanceID, channel, data, true, opts...)
}

// PublishToChannel publishes data on a channel from outside workflows: every broadcast subscriber
// receives it, and one competing subscriber, as with Publish from workflow code. It returns once
// the message is stored.
func PublishToChannel[T any](ctx context.Context, app *App, channel string, data T, opts ...PublishOption) error {
	return sendExternal(ctx, app, "", channel, data, false, opts...)
}

// sendExternal stores a message published outside workflow code. The storage
// write uses the caller's context, so inside a transaction the message commits
// or rolls back with it; only the wake runs later, on the event-work context.
func sendExternal[T any](ctx context.Context, app *App, instanceID, channel string, data T, direct bool, opts ...PublishOption) error {
	if _, ok := app.beginEventWork(); !ok {
		return ErrAppNotRunning
	}
	defer app.eventWG.Done()

	if channel == "" {
		return fmt.Errorf("%w: empty channel", ErrInvalidArgument)
	}
	if direct && instanceID == "" {
		return fmt.Errorf("%w: empty instance ID", ErrInvalidArgument)
	}

	options := &publishOptions{}
	for _, opt := range opts {
		opt(options)
	}
	payload, metadataJSON, err := encodeMessage(data, options.metadata)
	if err != nil {
		return err
	}

	physicalChannel := channel
	if direct {
		instance, err := app.storage.GetInstance(ctx, instanceID)
		if err != nil {
			return fmt.Errorf("failed to get workflow instance %s: %w", instanceID, err)
		}
		if instance == nil {
			return &WorkflowNotFoundError{InstanceID: instanceID}
		}
		switch instance.Status {
		case storage.StatusCompleted:
			return ErrWorkflowAlreadyCompleted
		case storage.StatusFailed:
			return ErrWorkflowAlreadyFailed
		case storage.StatusCancelled:
			return ErrWorkflowAlreadyCancelled
		}
		physicalChannel = channel + ":" + instanceID
	}

	if err := checkChannelSeal(ctx, app.storage, storage.CapabilityKindChannelPub, physicalChannel, options.capabilityToken); err != nil {
		return err
	}
	message, err := payload.publish(ctx, app.storage, physicalChannel, metadataJSON)
	if err != nil {
		return fmt.Errorf("failed to publish to channel: %w", err)
	}

	wake := func() error {
		wakeCtx, ok := app.beginEventWork()
		if !ok {
			// Shutdown has begun. The stored message stays pending, and the
			// requeue sweep of a running worker resumes its waiters.
			return nil
		}
		go func() {
			defer app.eventWG.Done()
			app.wakeWaitingChannelSubscribers(wakeCtx, message)
		}()
		return nil
	}
	if app.storage.InTransaction(ctx) {
		return app.storage.RegisterPostCommitCallback(ctx, wake)
	}
	return wake()
}
