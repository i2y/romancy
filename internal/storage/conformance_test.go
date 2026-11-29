package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Cross-dialect behavior that the actor-OS kernel relies on (see
// schema/SEMANTICS.md). Every test here runs on SQLite, and on PostgreSQL
// and MySQL under -tags integration.

// SEMANTICS §3b: sandbox state is inherited from a spawn parent or a
// continuation source and can never be cleared.
func TestStorage_SandboxedInheritance(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		mk := func(inst *WorkflowInstance) error {
			inst.WorkflowName = "wf"
			inst.Status = StatusRunning
			inst.InputData = []byte(`{}`)
			inst.StartedAt = time.Now()
			inst.UpdatedAt = inst.StartedAt
			return s.CreateInstance(ctx, inst)
		}
		sandboxed := func(id string) bool {
			t.Helper()
			inst, err := s.GetInstance(ctx, id)
			if err != nil || inst == nil {
				t.Fatalf("get %s: %v, %v", id, inst, err)
			}
			return inst.Sandboxed
		}

		if err := mk(&WorkflowInstance{InstanceID: "root"}); err != nil {
			t.Fatal(err)
		}
		if err := mk(&WorkflowInstance{InstanceID: "box", ParentInstanceID: "root", Sandboxed: true}); err != nil {
			t.Fatal(err)
		}
		if err := mk(&WorkflowInstance{InstanceID: "box-child", ParentInstanceID: "box"}); err != nil {
			t.Fatal(err)
		}
		if err := mk(&WorkflowInstance{InstanceID: "box-next", ContinuedFrom: "box"}); err != nil {
			t.Fatal(err)
		}
		if err := mk(&WorkflowInstance{InstanceID: "free-child", ParentInstanceID: "root"}); err != nil {
			t.Fatal(err)
		}
		if sandboxed("root") || !sandboxed("box") || !sandboxed("box-child") || !sandboxed("box-next") || sandboxed("free-child") {
			t.Fatalf("sandboxed: root=%v box=%v box-child=%v box-next=%v free-child=%v",
				sandboxed("root"), sandboxed("box"), sandboxed("box-child"), sandboxed("box-next"), sandboxed("free-child"))
		}
		if err := mk(&WorkflowInstance{InstanceID: "orphan", ParentInstanceID: "no-such-parent"}); err == nil {
			t.Fatal("creating a child of a missing parent should fail")
		}
	})
}

// SEMANTICS §1: fenced writes succeed for the holder — including writes that
// leave the row unchanged (MySQL reports 0 affected rows for those unless
// the connection uses clientFoundRows) — and fail for anyone else.
func TestStorage_FencedWrites(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "inst-f", "wf")
		holder := NewLockIdentity("worker-a")
		other := NewLockIdentity("worker-a") // same worker, different epoch

		if ok, err := s.TryAcquireLock(ctx, "inst-f", holder, 300); err != nil || !ok {
			t.Fatalf("acquire = %v, %v", ok, err)
		}
		if ok, err := s.TryAcquireLock(ctx, "inst-f", other, 300); err != nil || ok {
			t.Fatalf("second epoch acquire = %v, %v; want false", ok, err)
		}
		// Same status twice in quick succession: the second write changes nothing.
		for i := range 2 {
			if err := s.UpdateInstanceStatusIfLocked(ctx, "inst-f", StatusRunning, "", holder); err != nil {
				t.Fatalf("holder status write %d: %v", i, err)
			}
		}
		if err := s.RefreshLock(ctx, "inst-f", holder, 300); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		if err := s.RefreshLock(ctx, "inst-f", holder, 300); err != nil {
			t.Fatalf("immediate re-refresh: %v", err)
		}
		if err := s.UpdateInstanceStatusIfLocked(ctx, "inst-f", StatusFailed, "", other); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale-epoch status write = %v; want ErrLockNotHeld", err)
		}
		if err := s.RefreshLock(ctx, "inst-f", other, 300); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale-epoch refresh = %v; want ErrLockNotHeld", err)
		}
		ev := &HistoryEvent{InstanceID: "inst-f", ActivityID: "a:1", EventType: HistoryActivityCompleted,
			EventData: []byte(`{"r":1}`), DataType: "json"}
		if err := s.AppendHistoryIfLocked(ctx, ev, other); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale-epoch append = %v; want ErrLockNotHeld", err)
		}
		if err := s.AppendHistoryIfLocked(ctx, ev, holder); err != nil {
			t.Fatalf("holder append: %v", err)
		}
		if err := s.AppendHistoryIfLocked(ctx, ev, holder); err != nil {
			t.Fatalf("duplicate holder append should be a no-op: %v", err)
		}
		if err := s.UpdateInstanceInputIfLocked(ctx, "inst-f", []byte(`{"n":2}`), holder); err != nil {
			t.Fatalf("holder input write: %v", err)
		}
		if err := s.UpdateInstanceInputIfLocked(ctx, "inst-f", []byte(`{"n":2}`), holder); err != nil {
			t.Fatalf("holder identical input write: %v", err)
		}
		if err := s.UpdateInstanceOutputIfLocked(ctx, "inst-f", []byte(`{"done":true}`), other); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale-epoch output write = %v; want ErrLockNotHeld", err)
		}
		if err := s.UpdateInstanceOutputIfLocked(ctx, "inst-f", []byte(`{"done":true}`), holder); err != nil {
			t.Fatalf("holder output write: %v", err)
		}
		inst, err := s.GetInstance(ctx, "inst-f")
		if err != nil || inst.Status != StatusCompleted || string(inst.OutputData) != `{"done":true}` {
			t.Fatalf("instance = %+v, %v", inst, err)
		}
	})
}

// SEMANTICS §5: archiving history (Recur) must work against the real
// schema and keep the events, in order.
func TestStorage_ArchiveHistory(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "inst-r", "wf")
		for _, id := range []string{"step:1", "step:2", "step:3"} {
			if err := s.AppendHistory(ctx, &HistoryEvent{InstanceID: "inst-r", ActivityID: id,
				EventType: HistoryActivityCompleted, EventData: []byte(`"` + id + `"`), DataType: "json"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ArchiveHistory(ctx, "inst-r"); err != nil {
			t.Fatalf("archive: %v", err)
		}
		if live, _, err := s.GetHistoryPaginated(ctx, "inst-r", 0, 100); err != nil || len(live) != 0 {
			t.Fatalf("live history after archive = %d, %v", len(live), err)
		}
		arch, err := s.GetArchivedHistory(ctx, "inst-r")
		if err != nil || len(arch) != 3 {
			t.Fatalf("archived = %d, %v", len(arch), err)
		}
		for i, want := range []string{"step:1", "step:2", "step:3"} {
			if arch[i].ActivityID != want || string(arch[i].EventData) != `"`+want+`"` {
				t.Fatalf("archived[%d] = %+v", i, arch[i])
			}
		}
		// a second generation archives alongside the first
		if err := s.AppendHistory(ctx, &HistoryEvent{InstanceID: "inst-r", ActivityID: "step:1",
			EventType: HistoryActivityCompleted, EventData: []byte(`"gen2"`), DataType: "json"}); err != nil {
			t.Fatal(err)
		}
		if err := s.ArchiveHistory(ctx, "inst-r"); err != nil {
			t.Fatalf("archive gen2: %v", err)
		}
		if arch, err = s.GetArchivedHistory(ctx, "inst-r"); err != nil || len(arch) != 4 {
			t.Fatalf("archived gen2 = %d, %v", len(arch), err)
		}
	})
}

// SEMANTICS §6: registration is idempotent for the holder; the name stays
// exclusive against everyone else.
func TestStorage_RegisterActorNameIdempotent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "wf-n1", "wf")
		createTestInstance(t, ctx, s, "wf-n2", "wf")
		for i := range 2 {
			if err := s.RegisterActorName(ctx, "svc", "wf-n1", "go"); err != nil {
				t.Fatalf("register #%d by holder: %v", i, err)
			}
		}
		if err := s.RegisterActorName(ctx, "svc", "wf-n2", "go"); !errors.Is(err, ErrActorNameTaken) {
			t.Fatalf("register by other = %v; want ErrActorNameTaken", err)
		}
		if id, err := s.WhereisActor(ctx, "svc"); err != nil || id != "wf-n1" {
			t.Fatalf("whereis = %q, %v", id, err)
		}
	})
}

// SEMANTICS §5/§6: a recurred instance is alive — no DOWN, name kept — and a
// terminated actor's name is freed even when nobody monitored it.
func TestStorage_DownSweepLiveness(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		for _, id := range []string{"wf-watch", "wf-loop", "wf-gone"} {
			createTestInstance(t, ctx, s, id, "wf")
		}
		if err := s.RegisterActorName(ctx, "looper", "wf-loop", "go"); err != nil {
			t.Fatal(err)
		}
		if err := s.RegisterActorName(ctx, "goner", "wf-gone", "go"); err != nil {
			t.Fatal(err)
		}
		if err := s.MonitorActor(ctx, "wf-watch", "wf-loop", "mon:wf-watch"); err != nil {
			t.Fatal(err)
		}
		s.exec(t, ctx, `UPDATE workflow_instances SET status = 'recurred' WHERE instance_id = ?`, "wf-loop")
		s.exec(t, ctx, `UPDATE workflow_instances SET status = 'completed' WHERE instance_id = ?`, "wf-gone")

		if n, err := s.EmitActorDownForTerminated(ctx); err != nil || n != 0 {
			t.Fatalf("emit = %d, %v; want 0 (recurred is alive)", n, err)
		}
		if id, _ := s.WhereisActor(ctx, "looper"); id != "wf-loop" {
			t.Fatalf("recurred actor lost its name: whereis = %q", id)
		}
		if id, _ := s.WhereisActor(ctx, "goner"); id != "" {
			t.Fatalf("unmonitored terminated actor keeps its name: whereis = %q", id)
		}
		// the real termination is still reported
		s.exec(t, ctx, `UPDATE workflow_instances SET status = 'failed' WHERE instance_id = ?`, "wf-loop")
		if n, err := s.EmitActorDownForTerminated(ctx); err != nil || n != 1 {
			t.Fatalf("emit after failure = %d, %v; want 1", n, err)
		}
		data := s.queryString(t, ctx, `SELECT data FROM channel_messages WHERE channel = ?`, "mon:wf-watch")
		if want := `{"type":"DOWN","actor":"wf-loop","status":"failed"}`; data != want {
			t.Fatalf("down payload = %q, want %q", data, want)
		}
	})
}

// SEMANTICS §4: settling a task is idempotent for its claimant (a step
// re-executed after a crash) and a conflict for anyone else.
func TestStorage_CompleteTaskIdempotent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "wf-c1", "wf")
		if err := s.PostTask(ctx, &ActorTask{ID: "tc1", Channel: `q"\x`, Data: []byte(`{}`), State: "open"}); err != nil {
			t.Fatal(err)
		}
		if task, err := s.ClaimTask(ctx, `q"\x`, "wf-c1"); err != nil || task == nil || task.ID != "tc1" {
			t.Fatalf("claim = %+v, %v", task, err)
		}
		for i := range 2 {
			if err := s.CompleteTask(ctx, "tc1", "wf-c1", []byte(`{"ok":true}`), false); err != nil {
				t.Fatalf("complete #%d: %v", i, err)
			}
		}
		if err := s.CompleteTask(ctx, "tc1", "wf-c1", nil, true); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("fail after done = %v; want ErrTaskConflict", err)
		}
		if err := s.CompleteTask(ctx, "tc1", "wf-other", nil, false); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("complete by other = %v; want ErrTaskConflict", err)
		}
		if err := s.CompleteTask(ctx, "no-such-task", "wf-c1", nil, false); !errors.Is(err, ErrTaskNotFound) {
			t.Fatalf("complete missing = %v; want ErrTaskNotFound", err)
		}
		// lifecycle notices are valid JSON even for awkward channel names
		rows, err := s.db.QueryContext(ctx, s.rebind(`SELECT data FROM channel_messages WHERE channel = ?`), `q"\x:tasks`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		count := 0
		for rows.Next() {
			var data string
			if err := rows.Scan(&data); err != nil {
				t.Fatal(err)
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(data), &v); err != nil {
				t.Fatalf("notice %q is not JSON: %v", data, err)
			}
			count++
		}
		if count != 3 { // posted, claimed, state
			t.Fatalf("notices = %d; want 3", count)
		}
	})
}

func mustAcquire(t *testing.T, ctx context.Context, s Storage, instanceID, holder string) {
	t.Helper()
	if ok, err := s.TryAcquireLock(ctx, instanceID, holder, 300); err != nil || !ok {
		t.Fatalf("acquire %s as %s = %v, %v", instanceID, holder, ok, err)
	}
}

// waitOn suspends instanceID in Receive on channel as the engine does and
// returns with the lock released.
func waitOn(t *testing.T, ctx context.Context, s Storage, instanceID, channel string, mode ChannelMode, deadline *time.Time) {
	t.Helper()
	if err := s.SubscribeToChannel(ctx, instanceID, channel, mode); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	holder := NewLockIdentity("w")
	mustAcquire(t, ctx, s, instanceID, holder)
	registered, err := s.RegisterChannelReceiveAndReleaseLock(ctx, instanceID, channel, holder, "receive_"+channel+":1", deadline)
	if err != nil || !registered {
		t.Fatalf("register wait = %v, %v", registered, err)
	}
}

// SEMANTICS §3: a message is delivered only into a registered wait. A
// subscriber that is not waiting keeps the message pending for its next
// Receive: it is neither recorded under a history id no Receive reads nor,
// in competing mode, consumed.
func TestStorage_DeliverOnlyIntoWaits(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		for _, mode := range []ChannelMode{ChannelModeCompeting, ChannelModeBroadcast} {
			idle, waiting, ch := "idle-"+string(mode), "waiting-"+string(mode), "dw-"+string(mode)
			createTestInstance(t, ctx, s, idle, "wf")
			createTestInstance(t, ctx, s, waiting, "wf")
			if err := s.SubscribeToChannel(ctx, idle, ch, mode); err != nil {
				t.Fatal(err)
			}
			waitOn(t, ctx, s, waiting, ch, mode, nil)
			msgID, err := s.PublishToChannel(ctx, ch, []byte(`{"x":1}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			msg := &ChannelMessage{ID: msgID, Channel: ch, Data: []byte(`{"x":1}`)}

			res, err := s.DeliverChannelMessageWithLock(ctx, idle, ch, msg, NewLockIdentity("w"), 300)
			if err != nil || res != nil {
				t.Fatalf("%s: delivery to a non-waiting subscriber = %+v, %v; want skipped", mode, res, err)
			}
			if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM workflow_history WHERE instance_id = ?`, idle); n != "0" {
				t.Fatalf("%s: non-waiting subscriber got %s history rows", mode, n)
			}
			if holder := s.queryString(t, ctx, `SELECT COALESCE(locked_by, '') FROM workflow_instances WHERE instance_id = ?`, idle); holder != "" {
				t.Fatalf("%s: skipped delivery left the lock held by %q", mode, holder)
			}
			if pending, err := s.GetPendingChannelMessagesForInstance(ctx, idle, ch); err != nil || len(pending) != 1 {
				t.Fatalf("%s: pending for the idle subscriber = %d, %v; want the message still there", mode, len(pending), err)
			}

			res, err = s.DeliverChannelMessageWithLock(ctx, waiting, ch, msg, NewLockIdentity("w"), 300)
			if err != nil || res == nil {
				t.Fatalf("%s: delivery into the wait = %+v, %v", mode, res, err)
			}
			if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM workflow_history WHERE instance_id = ? AND activity_id = ?`, waiting, "receive_"+ch+":1"); n != "1" {
				t.Fatalf("%s: wait got %s history rows; want 1", mode, n)
			}
			if inst, _ := s.GetInstance(ctx, waiting); inst.Status != StatusRunning {
				t.Fatalf("%s: delivered instance is %s; want running", mode, inst.Status)
			}
		}
	})
}

// SEMANTICS §3: a delivery hands the waiting subscriber the oldest message it
// may receive now, whichever publish woke it. Each publish wakes the waiters
// after its commit, and the wakes of two publishes run in either order. Were
// the wake of the later message to deliver that message, the cursor would
// pass the earlier one: skipped if its own wake comes while the subscriber
// runs, and delivered with the cursor moved back if it comes once the
// subscriber waits again (the later message then comes twice).
func TestStorage_DeliverOldestFirst(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		publish := func(ch string, n int) *ChannelMessage {
			t.Helper()
			data := []byte(fmt.Sprintf(`{"n":%d}`, n))
			id, err := s.PublishToChannel(ctx, ch, data, nil)
			if err != nil {
				t.Fatal(err)
			}
			return &ChannelMessage{ID: id, Channel: ch, DataType: DataTypeJSON, Data: data}
		}
		// wake is the delivery to inst that the publish of trigger makes.
		wake := func(inst, ch string, trigger *ChannelMessage) {
			t.Helper()
			if _, err := s.DeliverChannelMessageWithLock(ctx, inst, ch, trigger, NewLockIdentity("w"), 300); err != nil {
				t.Fatalf("delivery to %s: %v", inst, err)
			}
			if holder := s.queryString(t, ctx, `SELECT COALESCE(locked_by, '') FROM workflow_instances WHERE instance_id = ?`, inst); holder != "" {
				t.Fatalf("the delivery to %s left the lock held by %q", inst, holder)
			}
		}
		// recorded is the message recorded as the receive of the wait
		// activityID (0 for none) and the channel the record names.
		recorded := func(inst, activityID string) (int64, string) {
			t.Helper()
			const where = ` FROM workflow_history WHERE instance_id = ? AND activity_id = ?`
			if s.queryString(t, ctx, `SELECT COUNT(*)`+where, inst, activityID) == "0" {
				return 0, ""
			}
			data := s.queryString(t, ctx, `SELECT event_data`+where, inst, activityID)
			var record struct {
				ID      int64  `json:"id"`
				Channel string `json:"channel_name"`
			}
			if err := json.Unmarshal([]byte(data), &record); err != nil {
				t.Fatalf("record %s: %v", data, err)
			}
			return record.ID, record.Channel
		}
		pendingIDs := func(inst, ch string) []int64 {
			t.Helper()
			pending, err := s.GetPendingChannelMessagesForInstance(ctx, inst, ch)
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]int64, 0, len(pending))
			for _, m := range pending {
				ids = append(ids, m.ID)
			}
			return ids
		}
		// resume runs inst as the engine does after a delivery: it takes the
		// messages pending on ch, the oldest first, then waits on ch again as
		// activityID. It returns the messages it took.
		resume := func(inst, ch, activityID string) []int64 {
			t.Helper()
			holder := NewLockIdentity("run")
			mustAcquire(t, ctx, s, inst, holder)
			took := pendingIDs(inst, ch)
			for _, id := range took {
				if err := s.UpdateDeliveryCursor(ctx, inst, ch, id); err != nil {
					t.Fatal(err)
				}
			}
			if registered, err := s.RegisterChannelReceiveAndReleaseLock(ctx, inst, ch, holder, activityID, nil); err != nil || !registered {
				t.Fatalf("wait again = %v, %v", registered, err)
			}
			return took
		}

		// The wake of the later message runs first. The wake of the earlier
		// one comes while the subscriber runs, or once it waits again. A
		// broadcast subscription and a direct channel (a mailbox) keep a
		// cursor alike.
		for _, tc := range []struct {
			name, inst, ch string
			waitsAgain     bool
		}{
			{"broadcast/late wake while running", "lr-b", "lr", false},
			{"direct/late wake while running", "lr-d", "lr:lr-d", false},
			{"broadcast/late wake once waiting again", "lw-b", "lw", true},
			{"direct/late wake once waiting again", "lw-d", "lw:lw-d", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				createTestInstance(t, ctx, s, tc.inst, "wf")
				waitOn(t, ctx, s, tc.inst, tc.ch, ChannelModeBroadcast, nil)
				firstWait, secondWait := "receive_"+tc.ch+":1", "receive_"+tc.ch+":2"
				m1, m2 := publish(tc.ch, 1), publish(tc.ch, 2)

				wake(tc.inst, tc.ch, m2)
				var got []int64 // the messages the subscriber gets, in order
				if id, _ := recorded(tc.inst, firstWait); id != 0 {
					got = append(got, id)
				}
				if tc.waitsAgain {
					got = append(got, resume(tc.inst, tc.ch, secondWait)...)
				}
				wake(tc.inst, tc.ch, m1)
				if id, _ := recorded(tc.inst, secondWait); id != 0 {
					got = append(got, id)
				}
				got = append(got, pendingIDs(tc.inst, tc.ch)...) // its next receive takes them
				if want := []int64{m1.ID, m2.ID}; !slices.Equal(got, want) {
					t.Fatalf("the subscriber gets messages %v; want %v, each once and in order", got, want)
				}
				if tc.waitsAgain {
					// Nothing to deliver: the wait is left as it was.
					sub, err := s.GetChannelSubscription(ctx, tc.inst, tc.ch)
					if err != nil || sub == nil || sub.ActivityID != secondWait {
						t.Fatalf("subscription after a delivery of nothing = %+v, %v; want the wait %s", sub, err, secondWait)
					}
					if inst, _ := s.GetInstance(ctx, tc.inst); inst.Status != StatusWaitingForMessage {
						t.Fatalf("instance after a delivery of nothing is %s; want it waiting", inst.Status)
					}
				}
			})
		}

		// A WaitEvent waits on the event type and on its direct channel, and
		// takes the oldest message of the two first (SEMANTICS §3c).
		t.Run("paired wait", func(t *testing.T) {
			createTestInstance(t, ctx, s, "pw", "wf")
			for _, ch := range []string{"pevt", "pevt:pw"} {
				if err := s.SubscribeToChannel(ctx, "pw", ch, ChannelModeBroadcast); err != nil {
					t.Fatal(err)
				}
			}
			holder := NewLockIdentity("w")
			mustAcquire(t, ctx, s, "pw", holder)
			if registered, err := s.RegisterChannelReceiveAndReleaseLock(ctx, "pw", "pevt", holder, "receive_pevt:1", nil, "pevt:pw"); err != nil || !registered {
				t.Fatalf("register = %v, %v", registered, err)
			}
			typed, targeted := publish("pevt", 1), publish("pevt:pw", 2)

			wake("pw", "pevt:pw", targeted)
			if id, ch := recorded("pw", "receive_pevt:1"); id != typed.ID || ch != "pevt" {
				t.Fatalf("the wake of the targeted event %d delivered %d on %q; want the older event %d on pevt", targeted.ID, id, ch, typed.ID)
			}
			if got := pendingIDs("pw", "pevt"); len(got) != 0 {
				t.Fatalf("pending on pevt = %v; want none", got)
			}
			if got := pendingIDs("pw", "pevt:pw"); !slices.Equal(got, []int64{targeted.ID}) {
				t.Fatalf("pending on pevt:pw = %v; want [%d]", got, targeted.ID)
			}
			for _, ch := range []string{"pevt", "pevt:pw"} {
				if sub, err := s.GetChannelSubscription(ctx, "pw", ch); err != nil || sub == nil || sub.ActivityID != "" {
					t.Fatalf("the delivery left the wait on %s: %+v, %v", ch, sub, err)
				}
			}
		})

		// A competing subscriber gets the first message it can claim: here
		// not the oldest, which another live instance holds a fresh claim on.
		// The claim rules already keep a competing message from going to two
		// consumers or none.
		t.Run("competing", func(t *testing.T) {
			createTestInstance(t, ctx, s, "cq", "wf")
			createTestInstance(t, ctx, s, "cq-other", "wf")
			waitOn(t, ctx, s, "cq", "cq-ch", ChannelModeCompeting, nil)
			if err := s.SubscribeToChannel(ctx, "cq-other", "cq-ch", ChannelModeCompeting); err != nil {
				t.Fatal(err)
			}
			q1, q2, q3 := publish("cq-ch", 1), publish("cq-ch", 2), publish("cq-ch", 3)
			if claimed, err := s.ClaimChannelMessage(ctx, q1.ID, "cq-other"); err != nil || !claimed {
				t.Fatalf("claim = %v, %v", claimed, err)
			}

			wake("cq", "cq-ch", q3)
			if id, _ := recorded("cq", "receive_cq-ch:1"); id != q2.ID {
				t.Fatalf("the wake of message %d delivered %d; want %d, the first one cq can claim", q3.ID, id, q2.ID)
			}
			for _, m := range []struct {
				id   int64
				left string
			}{{q1.ID, "1"}, {q2.ID, "0"}, {q3.ID, "1"}} {
				if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages WHERE id = ?`, m.id); n != m.left {
					t.Fatalf("message %d: %s rows left; want %s (the delivered message is consumed, the others kept)", m.id, n, m.left)
				}
			}
		})
	})
}

// SEMANTICS §1/§3: wait registration is a fenced write. A run that lost its
// lease can neither suspend the instance nor overwrite the live run's wait.
func TestStorage_WaitRegistrationFenced(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "inst-wr", "wf")
		if err := s.SubscribeToChannel(ctx, "inst-wr", "wr", ChannelModeBroadcast); err != nil {
			t.Fatal(err)
		}
		stale, live := NewLockIdentity("w"), NewLockIdentity("w")
		mustAcquire(t, ctx, s, "inst-wr", stale)
		if err := s.ReleaseLock(ctx, "inst-wr", stale); err != nil {
			t.Fatal(err)
		}
		mustAcquire(t, ctx, s, "inst-wr", live)

		if _, err := s.RegisterChannelReceiveAndReleaseLock(ctx, "inst-wr", "wr", stale, "receive_wr:9", nil); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("stale registration = %v; want ErrLockNotHeld", err)
		}
		if sub, err := s.GetChannelSubscription(ctx, "inst-wr", "wr"); err != nil || sub.ActivityID != "" {
			t.Fatalf("stale registration wrote the wait: %+v, %v", sub, err)
		}
		if inst, _ := s.GetInstance(ctx, "inst-wr"); inst.Status != StatusRunning || inst.LockedBy != live {
			t.Fatalf("instance = %s locked by %q; want running, held by the live run", inst.Status, inst.LockedBy)
		}
		if registered, err := s.RegisterChannelReceiveAndReleaseLock(ctx, "inst-wr", "wr", live, "receive_wr:1", nil); err != nil || !registered {
			t.Fatalf("live registration = %v, %v", registered, err)
		}
	})
}

// Terminal statuses are absorbing. A cancel that lands while a run holds the
// lock (the supervisor cancels without taking it) is not undone by that
// run's later status writes, and cancelling drops the instance's waits so
// no timer or receive timeout fires for it afterwards.
func TestStorage_TerminalStatusAbsorbing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "inst-ab", "wf")
		deadline := time.Now().Add(time.Hour)
		waitOn(t, ctx, s, "inst-ab", "ab", ChannelModeBroadcast, &deadline)
		if err := s.RegisterTimerSubscription(ctx, &TimerSubscription{InstanceID: "inst-ab", TimerID: "sleep:1",
			ExpiresAt: time.Now().Add(time.Hour), ActivityID: "sleep:1"}); err != nil {
			t.Fatal(err)
		}
		run := NewLockIdentity("w")
		mustAcquire(t, ctx, s, "inst-ab", run)

		if err := s.CancelInstance(ctx, "inst-ab", "test"); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM workflow_timer_subscriptions WHERE instance_id = ?`, "inst-ab"); n != "0" {
			t.Fatalf("cancel left %s timers", n)
		}
		if sub, err := s.GetChannelSubscription(ctx, "inst-ab", "ab"); err != nil || sub.ActivityID != "" || sub.TimeoutAt != nil {
			t.Fatalf("cancel left the channel wait: %+v, %v", sub, err)
		}
		for _, st := range []WorkflowStatus{StatusRunning, StatusWaitingForTimer, StatusCompleted} {
			if err := s.UpdateInstanceStatusIfLocked(ctx, "inst-ab", st, "", run); !errors.Is(err, ErrInstanceTerminated) {
				t.Fatalf("holder write %s over cancelled = %v; want ErrInstanceTerminated", st, err)
			}
		}
		// Rewriting the status it already has is a no-op, not a refusal (the
		// engine writes the output, which completes, then the status).
		if err := s.UpdateInstanceStatusIfLocked(ctx, "inst-ab", StatusCancelled, "", run); err != nil {
			t.Fatalf("holder rewrite of the same terminal status = %v; want nil", err)
		}
		// Completing writes the output and the status in one statement: over
		// a cancelled instance it is refused, and no output is written.
		if err := s.UpdateInstanceOutputIfLocked(ctx, "inst-ab", []byte(`"late"`), run); !errors.Is(err, ErrInstanceTerminated) {
			t.Fatalf("holder output write over cancelled = %v; want ErrInstanceTerminated", err)
		}
		if inst, _ := s.GetInstance(ctx, "inst-ab"); len(inst.OutputData) != 0 {
			t.Fatalf("output over cancelled = %s; want none", inst.OutputData)
		}
		if _, err := s.RegisterChannelReceiveAndReleaseLock(ctx, "inst-ab", "ab", run, "receive_ab:2", nil); !errors.Is(err, ErrInstanceTerminated) {
			t.Fatalf("wait registration over cancelled = %v; want ErrInstanceTerminated", err)
		}
		if err := s.UpdateInstanceStatusIfLocked(ctx, "inst-ab", StatusRunning, "", NewLockIdentity("w")); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("non-holder write = %v; want ErrLockNotHeld", err)
		}
		if inst, _ := s.GetInstance(ctx, "inst-ab"); inst.Status != StatusCancelled {
			t.Fatalf("status = %s; want cancelled", inst.Status)
		}
	})
}

// The requeue backstop flips a stranded wait back to running and clears it,
// so its stale deadline cannot fire a timeout into the resumed instance. The
// competing-mode check reads workflow_instances, which MySQL refuses inside
// an UPDATE of that table (error 1093).
func TestStorage_RequeueClearsWait(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		modes := []ChannelMode{ChannelModeCompeting, ChannelModeBroadcast}
		for _, mode := range modes {
			inst, ch := "inst-rq-"+string(mode), "rq-"+string(mode)
			createTestInstance(t, ctx, s, inst, "wf")
			deadline := time.Now().Add(time.Hour)
			waitOn(t, ctx, s, inst, ch, mode, &deadline)
			// Published after the registration, and the delivery was missed.
			if _, err := s.PublishToChannel(ctx, ch, []byte(`{"x":1}`), nil); err != nil {
				t.Fatal(err)
			}
		}
		n, err := s.RequeueChannelWaitsWithPending(ctx)
		if err != nil || n != len(modes) {
			t.Fatalf("requeue = %d, %v; want %d", n, err, len(modes))
		}
		for _, mode := range modes {
			inst, ch := "inst-rq-"+string(mode), "rq-"+string(mode)
			if got, _ := s.GetInstance(ctx, inst); got.Status != StatusRunning {
				t.Fatalf("%s: status = %s; want running", mode, got.Status)
			}
			if sub, err := s.GetChannelSubscription(ctx, inst, ch); err != nil || sub.ActivityID != "" || sub.TimeoutAt != nil {
				t.Fatalf("%s: requeue left the wait: %+v, %v", mode, sub, err)
			}
		}
		if n, err := s.RequeueChannelWaitsWithPending(ctx); err != nil || n != 0 {
			t.Fatalf("second requeue = %d, %v; want 0", n, err)
		}
	})
}

// A fenced history append is atomic with a lease steal (SEMANTICS §1): while
// the old holder's append is uncommitted the steal waits, so the new holder
// loads a history that already contains the record — or the append, having
// waited for a steal, is refused. A lock check that merely reads a snapshot
// lets the steal through, and the old run's record lands afterwards.
func TestStorage_FencedAppendOrdersSteal(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		s := d.Storage
		createTestInstance(t, ctx, s, "fa", "wf")
		mustAcquire(t, ctx, s, "fa", "old#1")
		d.exec(t, ctx, `UPDATE workflow_instances SET lock_expires_at = '2000-01-01 00:00:00' WHERE instance_id = ?`, "fa")

		txCtx, err := s.BeginTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendHistoryIfLocked(txCtx, &HistoryEvent{
			InstanceID: "fa", ActivityID: "act:1", EventType: HistoryActivityCompleted,
			EventData: []byte(`1`), DataType: "json",
		}, "old#1"); err != nil {
			_ = s.RollbackTransaction(txCtx)
			t.Fatalf("append as the holder: %v", err)
		}
		stolen := make(chan bool, 1)
		go func() {
			ok, err := s.TryAcquireLock(ctx, "fa", "new#1", 300)
			if err != nil {
				t.Errorf("steal: %v", err)
			}
			stolen <- ok
		}()
		select {
		case <-stolen:
			_ = s.RollbackTransaction(txCtx)
			t.Fatal("the lease was stolen while the old holder's fenced append was uncommitted")
		case <-time.After(300 * time.Millisecond):
		}
		if err := s.CommitTransaction(txCtx); err != nil {
			t.Fatal(err)
		}
		if !<-stolen {
			t.Fatal("the steal did not go through once the append committed")
		}
		if n, err := s.GetHistoryCount(ctx, "fa"); err != nil || n != 1 {
			t.Fatalf("history count = %d, %v; want the old holder's record", n, err)
		}
	})
}

// SEMANTICS §3: a message_id cursor that names no message on the channel
// is an error, not "read from the beginning"; the numeric cursor keeps
// working after the cursor message is gone.
func TestStorage_CursorReads(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		ids := make([]int64, 0, 3)
		for _, v := range []string{`"a"`, `"b"`, `"c"`} {
			id, err := s.PublishToChannel(ctx, "cur", []byte(v), nil)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if _, err := s.PublishToChannel(ctx, "cur-other", []byte(`"x"`), nil); err != nil {
			t.Fatal(err)
		}
		all, err := s.ChannelMessagesSince(ctx, "cur", "")
		if err != nil || len(all) != 3 {
			t.Fatalf("since \"\" = %d messages, %v; want 3", len(all), err)
		}
		since, err := s.ChannelMessagesSince(ctx, "cur", all[0].MessageID)
		if err != nil || len(since) != 2 || since[0].ID != ids[1] {
			t.Fatalf("since first = %+v, %v; want the last two", since, err)
		}
		if _, err := s.ChannelMessagesSince(ctx, "cur", "no-such-message"); !errors.Is(err, ErrCursorNotFound) {
			t.Fatalf("unknown cursor = %v; want ErrCursorNotFound", err)
		}
		other, err := s.ChannelMessagesSince(ctx, "cur-other", "")
		if err != nil || len(other) != 1 {
			t.Fatalf("other channel = %d, %v", len(other), err)
		}
		if _, err := s.ChannelMessagesSince(ctx, "cur", other[0].MessageID); !errors.Is(err, ErrCursorNotFound) {
			t.Fatalf("a cursor from another channel = %v; want ErrCursorNotFound", err)
		}

		if err := s.DeleteChannelMessage(ctx, ids[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ChannelMessagesSince(ctx, "cur", all[0].MessageID); !errors.Is(err, ErrCursorNotFound) {
			t.Fatalf("deleted cursor = %v; want ErrCursorNotFound", err)
		}
		after, err := s.ChannelMessagesAfter(ctx, "cur", ids[0])
		if err != nil || len(after) != 2 || after[0].ID != ids[1] || after[1].ID != ids[2] {
			t.Fatalf("after the deleted cursor = %+v, %v; want the last two", after, err)
		}
		if after[0].MessageID == "" {
			t.Fatal("messages read by id carry no message_id")
		}
		if rest, err := s.ChannelMessagesAfter(ctx, "cur", 0); err != nil || len(rest) != 2 {
			t.Fatalf("after 0 = %d, %v; want 2", len(rest), err)
		}
	})
}

// SEMANTICS §1: a recur drops the instance's compensations.
func TestStorage_ClearCompensations(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "comp-a", "wf")
		createTestInstance(t, ctx, s, "comp-b", "wf")
		for _, id := range []string{"comp-a", "comp-a", "comp-b"} {
			if err := s.AddCompensation(ctx, &CompensationEntry{
				InstanceID: id, ActivityID: "act:1", ActivityName: "act", Args: []byte(`{}`),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ClearCompensations(ctx, "comp-a"); err != nil {
			t.Fatal(err)
		}
		a, _ := s.GetCompensations(ctx, "comp-a")
		b, _ := s.GetCompensations(ctx, "comp-b")
		if len(a) != 0 || len(b) != 1 {
			t.Fatalf("compensations after clearing comp-a: a=%d b=%d; want 0 and 1", len(a), len(b))
		}
	})
}

// A claim takes only instances of the code version the worker runs.
func TestStorage_ClaimByVersion(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		for id, hash := range map[string]string{"cv-1": "hash-1", "cv-2": "hash-2", "cv-o": "hash-o"} {
			name := "wf-v"
			if id == "cv-o" {
				name = "wf-o"
			}
			now := time.Now()
			if err := s.CreateInstance(ctx, &WorkflowInstance{
				InstanceID: id, WorkflowName: name, SourceHash: hash, Status: StatusRunning,
				InputData: []byte(`{}`), StartedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.ClaimResumableWorkflows(ctx, "w1#1",
			[]WorkflowVersion{{Name: "wf-v", SourceHash: "hash-1"}, {Name: "wf-o"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		claimed := map[string]bool{}
		for _, wf := range got {
			claimed[wf.InstanceID] = true
		}
		if len(got) != 2 || !claimed["cv-1"] || !claimed["cv-o"] {
			t.Fatalf("claimed %v; want cv-1 (its version) and cv-o (any version), not cv-2", claimed)
		}
	})
}

// SEMANTICS §3a: the expiry sweep keeps each channel sealed — it deletes an
// expired grant only when an unexpired or a newer grant of the same
// (kind, target) remains (newer: created_at, then id).
func TestStorage_ExpirySweepKeepsSeal(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		past := time.Now().Add(-time.Hour)
		future := time.Now().Add(time.Hour)
		grant := func(id, target string, expires *time.Time) {
			t.Helper()
			if err := s.GrantCapability(ctx, &ActorCapability{
				ID: id, Kind: CapabilityKindChannelPub, Target: target, SecretHash: "h-" + id, ExpiresAt: expires,
			}); err != nil {
				t.Fatal(err)
			}
		}
		grant("cap-old", "t1", &past)
		grant("cap-new", "t1", &past)
		grant("cap-expired", "t2", &past)
		grant("cap-live", "t2", &future)
		grant("cap-tie-a", "t3", &past)
		grant("cap-tie-b", "t3", &past)
		grant("cap-only", "t4", &past)
		older := canonicalTS(time.Now().Add(-2 * time.Hour))
		s.exec(t, ctx, `UPDATE actor_capabilities SET created_at = ? WHERE id = ?`, older, "cap-old")
		tie := canonicalTS(time.Now().Add(-3 * time.Hour))
		s.exec(t, ctx, `UPDATE actor_capabilities SET created_at = ? WHERE id IN (?, ?)`, tie, "cap-tie-a", "cap-tie-b")

		n, err := s.DeleteExpiredCapabilities(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Fatalf("deleted %d grants; want 3 (cap-old, cap-expired, cap-tie-a)", n)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM actor_capabilities ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var left []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			left = append(left, id)
		}
		want := []string{"cap-live", "cap-new", "cap-only", "cap-tie-b"}
		if strings.Join(left, ",") != strings.Join(want, ",") {
			t.Fatalf("grants left = %v; want %v", left, want)
		}
	})
}

// Columns that hold an instance ID take any ID workflow_instances accepts
// (up to 255 characters): the owner and claimant checks compare the whole
// ID, so a truncated one would refuse the instance that owns the row.
func TestStorage_LongInstanceIDsInActorColumns(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		long := "inst-" + strings.Repeat("x", 245) // 250 characters
		if err := s.GrantCapability(ctx, &ActorCapability{
			ID: "cap-long", Kind: CapabilityKindChannelPub, Target: "long-ch", SecretHash: "h-long", GrantedBy: long,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.RevokeOwnCapability(ctx, "cap-long", long); err != nil {
			t.Fatalf("revoke by the granting instance: %v", err)
		}
		if err := s.FSPut(ctx, "/actor/"+long+"/state", []byte("v"), long, 0); err != nil {
			t.Fatal(err)
		}
		obj, err := s.FSGet(ctx, "/actor/"+long+"/state")
		if err != nil || obj == nil || obj.Owner != long {
			t.Fatalf("fs owner = %+v, %v", obj, err)
		}
		if err := s.PostTask(ctx, &ActorTask{ID: "task-long", Channel: "long-tasks", Data: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		task, err := s.ClaimTask(ctx, "long-tasks", long)
		if err != nil || task == nil || task.ClaimedBy != long {
			t.Fatalf("claimed = %+v, %v", task, err)
		}
		if err := s.CompleteTask(ctx, "task-long", long, []byte(`{}`), false); err != nil {
			t.Fatalf("complete by the claimant: %v", err)
		}
		if err := s.PutBlob(ctx, strings.Repeat("a", 64), []byte("b"), long); err != nil {
			t.Fatal(err)
		}
	})
}

// The framework column names the runtime that runs an instance, and each
// runtime claims only its own: an instance created for edda or shikibu keeps
// its framework on every dialect, and this worker's claim leaves it alone
// even when it registers a workflow of the same name.
func TestStorage_CreateInstanceKeepsFramework(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		created := map[string]string{"fw-default": "", "fw-go": "go", "fw-python": "python", "fw-ruby": "ruby"}
		for id, framework := range created {
			now := time.Now()
			if err := s.CreateInstance(ctx, &WorkflowInstance{
				InstanceID: id, WorkflowName: "wf-fw", Framework: framework, Status: StatusRunning,
				InputData: []byte(`{}`), StartedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		for id, want := range map[string]string{"fw-default": "go", "fw-go": "go", "fw-python": "python", "fw-ruby": "ruby"} {
			inst, err := s.GetInstance(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if inst.Framework != want {
				t.Errorf("%s: framework %q; want %q", id, inst.Framework, want)
			}
		}
		got, err := s.ClaimResumableWorkflows(ctx, "w1#1", []WorkflowVersion{{Name: "wf-fw"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		claimed := map[string]bool{}
		for _, wf := range got {
			claimed[wf.InstanceID] = true
		}
		if len(got) != 2 || !claimed["fw-default"] || !claimed["fw-go"] {
			t.Fatalf("claimed %v; want only the go instances", claimed)
		}
	})
}

// SEMANTICS §3: a direct channel is a mailbox. The instance's subscription to
// its own direct channel also gets the messages sent before it, while a
// broadcast subscription to any other channel starts at its latest message.
func TestStorage_DirectChannelIsAMailbox(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "inst-mb", "wf")
		for _, ch := range []string{"orders:inst-mb", "orders"} {
			if _, err := s.PublishToChannel(ctx, ch, []byte(`{"n":1}`), nil); err != nil {
				t.Fatal(err)
			}
			if err := s.SubscribeToChannel(ctx, "inst-mb", ch, ChannelModeBroadcast); err != nil {
				t.Fatal(err)
			}
		}
		if pending, err := s.GetPendingChannelMessagesForInstance(ctx, "inst-mb", "orders:inst-mb"); err != nil || len(pending) != 1 {
			t.Fatalf("direct channel pending = %d, %v; want the message sent before the subscription", len(pending), err)
		}
		if pending, err := s.GetPendingChannelMessagesForInstance(ctx, "inst-mb", "orders"); err != nil || len(pending) != 0 {
			t.Fatalf("broadcast pending = %d, %v; want none from before the subscription", len(pending), err)
		}
	})
}

// SEMANTICS §3c: one receive can wait on several channels (WaitEvent waits on
// the event type and on the instance's direct channel). A message pending on
// any of them keeps the instance running. Otherwise the wait is registered on
// each, its timeout on the first only, and ending it on one ends it on all.
func TestStorage_WaitOnSeveralChannels(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		subscribeBoth := func(inst string) {
			for _, ch := range []string{"evt", "evt:" + inst} {
				if err := s.SubscribeToChannel(ctx, inst, ch, ChannelModeBroadcast); err != nil {
					t.Fatal(err)
				}
			}
		}
		register := func(inst string, deadline *time.Time) bool {
			holder := NewLockIdentity("w")
			mustAcquire(t, ctx, s, inst, holder)
			registered, err := s.RegisterChannelReceiveAndReleaseLock(ctx, inst, "evt", holder, "receive_evt:1", deadline, "evt:"+inst)
			if err != nil {
				t.Fatalf("register %s: %v", inst, err)
			}
			return registered
		}
		waitOf := func(inst, ch string) *ChannelSubscription {
			sub, err := s.GetChannelSubscription(ctx, inst, ch)
			if err != nil || sub == nil {
				t.Fatalf("subscription %s/%s = %+v, %v", inst, ch, sub, err)
			}
			return sub
		}

		// A message pending on the second channel keeps the instance running.
		createTestInstance(t, ctx, s, "inst-wp", "wf")
		subscribeBoth("inst-wp")
		if _, err := s.PublishToChannel(ctx, "evt:inst-wp", []byte(`{"n":1}`), nil); err != nil {
			t.Fatal(err)
		}
		if register("inst-wp", nil) {
			t.Fatal("registered a wait while a message was pending on the second channel")
		}
		if inst, _ := s.GetInstance(ctx, "inst-wp"); inst.Status != StatusRunning || inst.LockedBy != "" {
			t.Fatalf("instance = %s locked by %q; want running and unlocked", inst.Status, inst.LockedBy)
		}

		// Registered on both, the timeout on the first; a delivery on the
		// second ends the wait on both.
		createTestInstance(t, ctx, s, "inst-ws", "wf")
		subscribeBoth("inst-ws")
		deadline := time.Now().Add(time.Hour)
		if !register("inst-ws", &deadline) {
			t.Fatal("wait not registered")
		}
		if first := waitOf("inst-ws", "evt"); first.ActivityID != "receive_evt:1" || first.TimeoutAt == nil {
			t.Fatalf("first channel wait = %+v; want the activity and the timeout", first)
		}
		if second := waitOf("inst-ws", "evt:inst-ws"); second.ActivityID != "receive_evt:1" || second.TimeoutAt != nil {
			t.Fatalf("second channel wait = %+v; want the activity and no timeout", second)
		}
		msgID, err := s.PublishToChannel(ctx, "evt:inst-ws", []byte(`{"n":2}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		msg := &ChannelMessage{ID: msgID, Channel: "evt:inst-ws", Data: []byte(`{"n":2}`)}
		if res, err := s.DeliverChannelMessageWithLock(ctx, "inst-ws", "evt:inst-ws", msg, NewLockIdentity("w"), 300); err != nil || res == nil {
			t.Fatalf("delivery on the second channel = %+v, %v", res, err)
		}
		for _, ch := range []string{"evt", "evt:inst-ws"} {
			if sub := waitOf("inst-ws", ch); sub.ActivityID != "" || sub.TimeoutAt != nil {
				t.Fatalf("delivery left the wait on %s: %+v", ch, sub)
			}
		}

		// Clearing the wait on the first channel (a timeout) clears both.
		createTestInstance(t, ctx, s, "inst-wt", "wf")
		subscribeBoth("inst-wt")
		if !register("inst-wt", &deadline) {
			t.Fatal("wait not registered")
		}
		if err := s.ClearChannelWaitingState(ctx, "inst-wt", "evt"); err != nil {
			t.Fatal(err)
		}
		for _, ch := range []string{"evt", "evt:inst-wt"} {
			if sub := waitOf("inst-wt", ch); sub.ActivityID != "" || sub.TimeoutAt != nil {
				t.Fatalf("clearing the first channel left the wait on %s: %+v", ch, sub)
			}
		}
	})
}

// SEMANTICS §3: a message's data is JSON or bytes. Bytes are stored in a
// binary message (data_type 'binary', data_binary), every read returns them
// as bytes, and the record of their delivery holds them in base64 with
// "data_type": "binary".
func TestStorage_BinaryMessages(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		const ch = "blobs"
		createTestInstance(t, ctx, s, "bin-idle", "wf")
		createTestInstance(t, ctx, s, "bin-waiting", "wf")
		if err := s.SubscribeToChannel(ctx, "bin-idle", ch, ChannelModeBroadcast); err != nil {
			t.Fatal(err)
		}
		waitOn(t, ctx, s, "bin-waiting", ch, ChannelModeBroadcast, nil)

		data := []byte{0xff, 0x00, 'a'}
		id, err := s.PublishBinaryToChannel(ctx, ch, data, []byte(`{"k":"v"}`))
		if err != nil {
			t.Fatal(err)
		}
		emptyID, err := s.PublishBinaryToChannel(ctx, ch, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.queryString(t, ctx, `SELECT data_type FROM channel_messages WHERE id = ?`, id); got != DataTypeBinary {
			t.Fatalf("data_type = %q; want binary", got)
		}
		if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages WHERE id = ? AND data IS NULL AND data_binary IS NOT NULL`, emptyID); n != "1" {
			t.Fatalf("empty bytes are not a binary row with empty data_binary")
		}

		check := func(read string, msgs []*ChannelMessage, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", read, err)
			}
			if len(msgs) != 2 || msgs[0].ID != id || msgs[1].ID != emptyID {
				t.Fatalf("%s returned %d messages: %+v", read, len(msgs), msgs)
			}
			if !msgs[0].IsBinary() || !bytes.Equal(msgs[0].DataBinary, data) || len(msgs[0].Data) != 0 {
				t.Fatalf("%s: message = %q %x %q; want binary %x", read, msgs[0].DataType, msgs[0].DataBinary, msgs[0].Data, data)
			}
			if !msgs[1].IsBinary() || len(msgs[1].DataBinary) != 0 {
				t.Fatalf("%s: empty message = %q %x", read, msgs[1].DataType, msgs[1].DataBinary)
			}
		}
		msgs, err := s.GetPendingChannelMessages(ctx, ch, 0, 10)
		check("GetPendingChannelMessages", msgs, err)
		msgs, err = s.GetPendingChannelMessagesForInstance(ctx, "bin-idle", ch)
		check("GetPendingChannelMessagesForInstance", msgs, err)
		msgs, err = s.ChannelMessagesAfter(ctx, ch, 0)
		check("ChannelMessagesAfter", msgs, err)

		message := &ChannelMessage{ID: id, Channel: ch, DataType: DataTypeBinary, DataBinary: data, Metadata: []byte(`{"k":"v"}`)}
		res, err := s.DeliverChannelMessageWithLock(ctx, "bin-waiting", ch, message, NewLockIdentity("w"), 300)
		if err != nil || res == nil {
			t.Fatalf("delivery into the wait = %+v, %v", res, err)
		}
		recorded := s.queryString(t, ctx, `SELECT event_data FROM workflow_history WHERE instance_id = ? AND activity_id = ?`, "bin-waiting", "receive_"+ch+":1")
		var record map[string]any
		if err := json.Unmarshal([]byte(recorded), &record); err != nil {
			t.Fatalf("record %s: %v", recorded, err)
		}
		if record["data_type"] != DataTypeBinary || record["data"] != "/wBh" {
			t.Fatalf("record = %s; want the bytes in base64 with data_type binary", recorded)
		}
	})
}
