package storage

import (
	"context"
	"fmt"
	"sort"
)

// waitSubscription is one of the subscriptions that a wait is registered on.
// A Receive waits on one channel; WaitEvent waits on the event type and on
// the instance's own direct channel (RegisterChannelReceiveAndReleaseLock's
// alsoChannels), with the same activity id.
type waitSubscription struct {
	channel string
	mode    ChannelMode
}

// waitSubscriptions lists the subscriptions of instanceID that the wait
// activityID is registered on.
func waitSubscriptions(ctx context.Context, conn Executor, d Driver, instanceID, activityID string) ([]waitSubscription, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT channel, mode FROM channel_subscriptions
		WHERE instance_id = `+d.Placeholder(1)+` AND activity_id = `+d.Placeholder(2),
		instanceID, activityID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var subs []waitSubscription
	for rows.Next() {
		var sub waitSubscription
		var mode string
		if err := rows.Scan(&sub.channel, &mode); err != nil {
			return nil, err
		}
		sub.mode = ChannelMode(mode)
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// pendingReader is what nextDelivery reads through: a driver, on the
// delivery's transaction.
type pendingReader interface {
	GetPendingChannelMessagesForInstance(ctx context.Context, instanceID, channelName string) ([]*ChannelMessage, error)
	ClaimChannelMessage(ctx context.Context, messageID int64, instanceID string) (bool, error)
}

// nextDelivery picks the message that a delivery hands a waiting instance:
// the oldest message that the instance may receive now on the subscriptions
// its wait is registered on. On a broadcast subscription (a direct channel is
// one) that is the first message after the instance's cursor; on a competing
// one, the first message the instance can claim under the claim rules, which
// nextDelivery claims. Across the subscriptions of one wait the smaller row
// id comes first, as Receive takes them. It returns nil when there is nothing
// to deliver.
//
// The message whose publish woke the instance plays no part. The wakes of
// two publishes run after their commits, in either order: delivering the
// later message first would move the cursor past the earlier one, and the
// wake of the earlier one, coming once the instance waits again, would move
// it back. The caller holds the instance lock, so the instance takes no
// message in between.
func nextDelivery(ctx context.Context, r pendingReader, instanceID string, subs []waitSubscription) (*ChannelMessage, ChannelMode, error) {
	type candidate struct {
		message *ChannelMessage
		mode    ChannelMode
	}
	var candidates []candidate
	for _, sub := range subs {
		pending, err := r.GetPendingChannelMessagesForInstance(ctx, instanceID, sub.channel)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read pending messages: %w", err)
		}
		for _, m := range pending {
			candidates = append(candidates, candidate{message: m, mode: sub.mode})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].message.ID < candidates[j].message.ID
	})
	for _, c := range candidates {
		if c.mode == ChannelModeCompeting {
			claimed, err := r.ClaimChannelMessage(ctx, c.message.ID, instanceID)
			if err != nil {
				return nil, "", fmt.Errorf("failed to claim message: %w", err)
			}
			if !claimed {
				continue // another live instance holds a fresh claim on it
			}
		}
		return c.message, c.mode, nil
	}
	return nil, "", nil
}
