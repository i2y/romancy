package storage

import (
	"context"
	"testing"
	"time"
)

func TestStorage_RemoveTimerSubscriptionByID(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d.Storage, "timer-by-id", "wf")
		sub := &TimerSubscription{
			InstanceID: "timer-by-id",
			TimerID:    "sleep:1",
			ActivityID: "sleep:1",
			ExpiresAt:  time.Now().Add(-time.Minute),
		}
		register := func() *TimerSubscription {
			t.Helper()
			if err := d.RegisterTimerSubscription(ctx, sub); err != nil {
				t.Fatalf("register timer: %v", err)
			}
			timers, err := d.FindExpiredTimers(ctx, 10)
			if err != nil {
				t.Fatalf("find timer: %v", err)
			}
			if len(timers) != 1 {
				t.Fatalf("expired timers = %d; want 1", len(timers))
			}
			return timers[0]
		}

		first := register()
		removed, err := d.RemoveTimerSubscriptionByID(ctx, first.ID)
		if err != nil || !removed {
			t.Fatalf("first removal = %v, %v; want true, nil", removed, err)
		}
		removed, err = d.RemoveTimerSubscriptionByID(ctx, first.ID)
		if err != nil || removed {
			t.Fatalf("second removal of the same row = %v, %v; want false, nil", removed, err)
		}

		second := register()
		if second.ID == first.ID {
			t.Fatalf("the replacement row reused id %d; the test needs another id", first.ID)
		}
		removed, err = d.RemoveTimerSubscriptionByID(ctx, first.ID)
		if err != nil || removed {
			t.Fatalf("removal by the old id = %v, %v; want false, nil", removed, err)
		}
		if n := d.queryString(t, ctx, `SELECT COUNT(*) FROM workflow_timer_subscriptions WHERE instance_id = ? AND timer_id = ?`,
			"timer-by-id", "sleep:1"); n != "1" {
			t.Fatalf("rows with the replacement key = %s; want 1", n)
		}

		txCtx, err := d.BeginTransaction(ctx)
		if err != nil {
			t.Fatalf("begin transaction: %v", err)
		}
		removed, err = d.RemoveTimerSubscriptionByID(txCtx, second.ID)
		if err != nil || !removed {
			t.Fatalf("transactional removal = %v, %v; want true, nil", removed, err)
		}
		if err := d.RollbackTransaction(txCtx); err != nil {
			t.Fatalf("rollback transaction: %v", err)
		}
		if n := d.queryString(t, ctx, `SELECT COUNT(*) FROM workflow_timer_subscriptions WHERE id = ?`, second.ID); n != "1" {
			t.Fatalf("rows after rollback = %s; want 1", n)
		}
	})
}
