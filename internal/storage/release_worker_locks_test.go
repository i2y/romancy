package storage

import (
	"context"
	"testing"
	"time"
)

func createReleaseLockTestInstance(t *testing.T, ctx context.Context, s Storage, instanceID, framework string) {
	t.Helper()
	now := time.Now()
	if err := s.CreateInstance(ctx, &WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: "wf",
		Framework:    framework,
		Status:       StatusRunning,
		InputData:    []byte(`{}`),
		StartedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		t.Fatalf("failed to create instance %s: %v", instanceID, err)
	}
}

func lockTestInstance(t *testing.T, ctx context.Context, s Storage, instanceID, holder string) {
	t.Helper()
	if ok, err := s.TryAcquireLock(ctx, instanceID, holder, 3600); err != nil || !ok {
		t.Fatalf("failed to lock %s with %s: ok=%v err=%v", instanceID, holder, ok, err)
	}
}

func TestStorage_ReleaseLocksOfWorker(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		const hex16 = "0123456789abcdef"
		w1Holder := "w1#" + hex16
		rows := []struct {
			instanceID string
			framework  string
			holder     string
		}{
			{"inst-release", "go", w1Holder},
			{"inst-python", "python", w1Holder},
			{"inst-w1x", "go", "w1x#" + hex16},
			{"inst-w1hashb", "go", "w1#b#" + hex16},
			{"inst-plain", "go", "w1"},
			{"inst-w2", "go", "w2#" + hex16},
			// MySQL's default collation would match "W1" to "w1".
			{"inst-upper", "go", "W1#" + hex16},
		}
		for _, row := range rows {
			createReleaseLockTestInstance(t, ctx, s, row.instanceID, row.framework)
			lockTestInstance(t, ctx, s, row.instanceID, row.holder)
		}
		s.exec(t, ctx, `UPDATE workflow_instances SET updated_at = '2001-01-01 00:00:00' WHERE instance_id = ?`, "inst-release")

		if ok, err := s.TryAcquireSystemLock(ctx, "romancy_leader", w1Holder, 3600); err != nil || !ok {
			t.Fatalf("failed to hold romancy_leader: ok=%v err=%v", ok, err)
		}
		if ok, err := s.TryAcquireSystemLock(ctx, "another_lock", w1Holder, 3600); err != nil || !ok {
			t.Fatalf("failed to hold another_lock: ok=%v err=%v", ok, err)
		}

		released, err := s.ReleaseLocksOfWorker(ctx, "w1", "romancy_leader")
		if err != nil {
			t.Fatalf("ReleaseLocksOfWorker: %v", err)
		}
		if released != 1 {
			t.Fatalf("released instance locks = %d, want 1", released)
		}

		for _, row := range rows {
			inst, err := s.GetInstance(ctx, row.instanceID)
			if err != nil || inst == nil {
				t.Fatalf("get %s: inst=%v err=%v", row.instanceID, inst, err)
			}
			if inst.Status != StatusRunning {
				t.Errorf("%s status = %q, want running", row.instanceID, inst.Status)
			}
			if inst.Framework != row.framework {
				t.Errorf("%s framework = %q, want %q", row.instanceID, inst.Framework, row.framework)
			}
			if row.instanceID == "inst-release" {
				if inst.LockedBy != "" || inst.LockedAt != nil || inst.LockExpiresAt != nil {
					t.Errorf("%s lock after release: by=%q at=%v expires=%v", row.instanceID, inst.LockedBy, inst.LockedAt, inst.LockExpiresAt)
				}
				if inst.UpdatedAt.Year() == 2001 {
					t.Errorf("%s updated_at was not updated", row.instanceID)
				}
				continue
			}
			if inst.LockedBy != row.holder || inst.LockedAt == nil || inst.LockExpiresAt == nil {
				t.Errorf("%s lock after release: by=%q at=%v expires=%v, want holder %q", row.instanceID, inst.LockedBy, inst.LockedAt, inst.LockExpiresAt, row.holder)
			}
		}

		countSystemLock := func(name string) int {
			t.Helper()
			var n int
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM system_locks WHERE lock_name = ?`), name).Scan(&n); err != nil {
				t.Fatalf("count system lock %s: %v", name, err)
			}
			return n
		}
		if n := countSystemLock("romancy_leader"); n != 0 {
			t.Errorf("romancy_leader rows = %d, want 0", n)
		}
		if n := countSystemLock("another_lock"); n != 1 {
			t.Errorf("another_lock rows = %d, want 1", n)
		} else if holder := s.queryString(t, ctx, `SELECT locked_by FROM system_locks WHERE lock_name = ?`, "another_lock"); holder != w1Holder {
			t.Errorf("another_lock holder = %q, want %q", holder, w1Holder)
		}
	})
}

func TestStorage_ReleaseLocksOfWorkerLikeWildcards(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		const hex16 = "0123456789abcdef"
		worker := "w%_"
		ownHolder := worker + "#" + hex16
		otherHolder := "wXX#" + hex16

		createReleaseLockTestInstance(t, ctx, s, "inst-like-own", "go")
		lockTestInstance(t, ctx, s, "inst-like-own", ownHolder)
		createReleaseLockTestInstance(t, ctx, s, "inst-like-other", "go")
		lockTestInstance(t, ctx, s, "inst-like-other", otherHolder)

		released, err := s.ReleaseLocksOfWorker(ctx, worker)
		if err != nil {
			t.Fatalf("ReleaseLocksOfWorker: %v", err)
		}
		if released != 1 {
			t.Fatalf("released instance locks = %d, want 1", released)
		}

		own, err := s.GetInstance(ctx, "inst-like-own")
		if err != nil || own == nil {
			t.Fatalf("get own: inst=%v err=%v", own, err)
		}
		if own.LockedBy != "" {
			t.Errorf("own holder after release = %q, want released", own.LockedBy)
		}
		other, err := s.GetInstance(ctx, "inst-like-other")
		if err != nil || other == nil {
			t.Fatalf("get other: inst=%v err=%v", other, err)
		}
		if other.LockedBy != otherHolder {
			t.Errorf("other holder after release = %q, want %q", other.LockedBy, otherHolder)
		}
	})
}
