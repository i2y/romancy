package storage

import (
	"context"
	"testing"
	"time"
)

func TestRoundUpDeadline(t *testing.T) {
	base := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct{ in, want time.Time }{
		{base, base},
		{base.Add(time.Nanosecond), base.Add(time.Second)},
		{base.Add(300 * time.Millisecond), base.Add(time.Second)},
		{base.Add(999 * time.Millisecond), base.Add(time.Second)},
		{base.Add(time.Second), base.Add(time.Second)},
	} {
		if got := RoundUpDeadline(c.in); !got.Equal(c.want) {
			t.Errorf("RoundUpDeadline(%v) = %v; want %v", c.in, got, c.want)
		}
	}
}

func createFrameworkTestInstance(t *testing.T, ctx context.Context, s Storage, instanceID, framework string) {
	t.Helper()
	now := time.Now()
	if err := s.CreateInstance(ctx, &WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: "deadline_wf",
		Framework:    framework,
		Status:       StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		t.Fatalf("failed to create instance %s: %v", instanceID, err)
	}
}

func requireUTCTime(t *testing.T, at time.Time, want time.Time) {
	t.Helper()
	if at.Location() != time.UTC {
		t.Fatalf("deadline location = %s; want UTC", at.Location())
	}
	if !at.Equal(want) {
		t.Fatalf("deadline = %s; want %s", at, want)
	}
}

func TestStorage_NextTimerExpiry(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, ok, err := d.NextTimerExpiry(ctx); err != nil || ok {
			t.Fatalf("empty NextTimerExpiry = ok %v, err %v; want false, nil", ok, err)
		}

		base := time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)
		createFrameworkTestInstance(t, ctx, d.Storage, "timer-python", "python")
		if err := d.RegisterTimerSubscription(ctx, &TimerSubscription{
			InstanceID: "timer-python", TimerID: "sleep:1", ActivityID: "sleep:1", ExpiresAt: base,
		}); err != nil {
			t.Fatalf("register python timer: %v", err)
		}
		if _, ok, err := d.NextTimerExpiry(ctx); err != nil || ok {
			t.Fatalf("NextTimerExpiry with only another framework = ok %v, err %v; want false, nil", ok, err)
		}

		createFrameworkTestInstance(t, ctx, d.Storage, "timer-late", "")
		createFrameworkTestInstance(t, ctx, d.Storage, "timer-early", "")
		late := base.Add(2 * time.Hour)
		early := base.Add(time.Hour)
		for _, timer := range []*TimerSubscription{
			{InstanceID: "timer-late", TimerID: "sleep:1", ActivityID: "sleep:1", ExpiresAt: late},
			{InstanceID: "timer-early", TimerID: "sleep:1", ActivityID: "sleep:1", ExpiresAt: early},
		} {
			if err := d.RegisterTimerSubscription(ctx, timer); err != nil {
				t.Fatalf("register timer %s: %v", timer.InstanceID, err)
			}
		}

		at, ok, err := d.NextTimerExpiry(ctx)
		if err != nil || !ok {
			t.Fatalf("NextTimerExpiry = ok %v, err %v; want true, nil", ok, err)
		}
		requireUTCTime(t, at, early)
	})
}

func registerDeadlineTestWait(t *testing.T, ctx context.Context, d *testDB, instanceID, channel string, timeoutAt time.Time) {
	t.Helper()
	holder := NewLockIdentity("deadline-test")
	acquired, err := d.TryAcquireLock(ctx, instanceID, holder, 300)
	if err != nil || !acquired {
		t.Fatalf("acquire lock for %s = %v, %v", instanceID, acquired, err)
	}
	registered, err := d.RegisterChannelReceiveAndReleaseLock(ctx, instanceID, channel, holder, "receive:1", &timeoutAt)
	if err != nil || !registered {
		t.Fatalf("register wait for %s = %v, %v", instanceID, registered, err)
	}
}

func TestStorage_NextChannelTimeout(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, ok, err := d.NextChannelTimeout(ctx); err != nil || ok {
			t.Fatalf("empty NextChannelTimeout = ok %v, err %v; want false, nil", ok, err)
		}

		base := time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC)
		createFrameworkTestInstance(t, ctx, d.Storage, "wait-python", "python")
		if err := d.SubscribeToChannel(ctx, "wait-python", "deadline-ch", ChannelModeBroadcast); err != nil {
			t.Fatalf("subscribe python: %v", err)
		}
		registerDeadlineTestWait(t, ctx, d, "wait-python", "deadline-ch", base)
		if _, ok, err := d.NextChannelTimeout(ctx); err != nil || ok {
			t.Fatalf("NextChannelTimeout with only another framework = ok %v, err %v; want false, nil", ok, err)
		}

		// A subscription whose columns do not describe a registered wait is
		// not a pending timeout, even when timeout_at was left set.
		createFrameworkTestInstance(t, ctx, d.Storage, "wait-not-registered", "")
		if err := d.SubscribeToChannel(ctx, "wait-not-registered", "deadline-ch", ChannelModeBroadcast); err != nil {
			t.Fatalf("subscribe unregistered wait: %v", err)
		}
		d.exec(t, ctx, `UPDATE channel_subscriptions SET timeout_at = ? WHERE instance_id = ?`, canonicalTS(base), "wait-not-registered")
		if _, ok, err := d.NextChannelTimeout(ctx); err != nil || ok {
			t.Fatalf("NextChannelTimeout without a registered wait = ok %v, err %v; want false, nil", ok, err)
		}

		createFrameworkTestInstance(t, ctx, d.Storage, "wait-late", "")
		createFrameworkTestInstance(t, ctx, d.Storage, "wait-early", "")
		for _, instanceID := range []string{"wait-late", "wait-early"} {
			if err := d.SubscribeToChannel(ctx, instanceID, "deadline-ch", ChannelModeBroadcast); err != nil {
				t.Fatalf("subscribe %s: %v", instanceID, err)
			}
		}
		late := base.Add(2 * time.Hour)
		early := base.Add(time.Hour)
		registerDeadlineTestWait(t, ctx, d, "wait-late", "deadline-ch", late)
		registerDeadlineTestWait(t, ctx, d, "wait-early", "deadline-ch", early)

		at, ok, err := d.NextChannelTimeout(ctx)
		if err != nil || !ok {
			t.Fatalf("NextChannelTimeout = ok %v, err %v; want true, nil", ok, err)
		}
		requireUTCTime(t, at, early)
	})
}
