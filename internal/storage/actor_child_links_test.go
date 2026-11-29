package storage

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
)

// Targeted DOWN emission shares the sweep's consume-before-publish rule: a
// concurrent sweep may take some monitors, but every monitor gets one DOWN.
func TestStorage_EmitActorDownForTargetConcurrentSweep(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		const watchers = 5
		for round := range 3 {
			target := "dt-target-" + strconv.Itoa(round)
			createTestInstance(t, ctx, s, target, "wf")
			if err := s.RegisterActorName(ctx, "dt-name-"+strconv.Itoa(round), target, "go"); err != nil {
				t.Fatal(err)
			}
			for i := range watchers {
				watcher := fmt.Sprintf("dt-w%d-%d", round, i)
				createTestInstance(t, ctx, s, watcher, "wf")
				if err := s.MonitorActor(ctx, watcher, target, "down:"+watcher); err != nil {
					t.Fatal(err)
				}
			}
			s.exec(t, ctx, `UPDATE workflow_instances SET status = 'completed' WHERE instance_id = ?`, target)

			var wg sync.WaitGroup
			var targeted []*ChannelMessage
			var swept int
			var targetErr, sweepErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				targeted, targetErr = s.EmitActorDownForTarget(ctx, target)
			}()
			go func() {
				defer wg.Done()
				swept, sweepErr = s.EmitActorDownForTerminated(ctx)
			}()
			wg.Wait()
			if targetErr != nil || sweepErr != nil {
				t.Fatalf("targeted: %v, sweep: %v", targetErr, sweepErr)
			}
			if got := len(targeted) + swept; got != watchers {
				t.Fatalf("round %d emitted %d DOWNs; want %d", round, got, watchers)
			}
			for i := range watchers {
				watcher := fmt.Sprintf("dt-w%d-%d", round, i)
				if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages WHERE channel = ?`, "down:"+watcher); n != "1" {
					t.Fatalf("%s has %s DOWNs; want 1", watcher, n)
				}
			}
			if id, err := s.WhereisActor(ctx, "dt-name-"+strconv.Itoa(round)); err != nil || id != "" {
				t.Fatalf("whereis after targeted emission = %q, %v; want the name free", id, err)
			}
		}
	})
}

func TestStorage_EmitActorDownForTargetLiveTarget(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "live-watcher", "wf")
		createTestInstance(t, ctx, s, "live-target", "wf")
		if err := s.MonitorActor(ctx, "live-watcher", "live-target", "down:live-watcher"); err != nil {
			t.Fatal(err)
		}
		msgs, err := s.EmitActorDownForTarget(ctx, "live-target")
		if err != nil || len(msgs) != 0 {
			t.Fatalf("EmitActorDownForTarget = %d messages, %v; want none", len(msgs), err)
		}
		if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM actor_monitors`); n != "1" {
			t.Fatalf("%s monitor rows; want the live target's monitor kept", n)
		}
		if n := s.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages`); n != "0" {
			t.Fatalf("%s channel messages; want none", n)
		}
	})
}

func TestStorage_ListLinkedTargets(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "parent-a", "wf")
		createTestInstance(t, ctx, s, "parent-b", "wf")
		createTestInstance(t, ctx, s, "parent-live", "wf")
		for _, id := range []string{"child-a1", "child-a2", "child-b1", "child-ended", "child-watch", "child-live-parent"} {
			createTestInstance(t, ctx, s, id, "wf")
		}
		s.exec(t, ctx, `UPDATE workflow_instances SET status = 'completed' WHERE instance_id IN ('parent-a', 'parent-b')`)
		s.exec(t, ctx, `UPDATE workflow_instances SET status = 'failed' WHERE instance_id = 'child-ended'`)

		monitor := func(watcher, target, channel string) {
			t.Helper()
			if err := s.MonitorActor(ctx, watcher, target, channel); err != nil {
				t.Fatal(err)
			}
		}
		monitor("parent-a", "child-a1", "romancy.link.child-a1:parent-a")
		monitor("parent-a", "child-a2", "romancy.link.child-a2:parent-a")
		monitor("parent-b", "child-b1", "romancy.link.child-b1:parent-b")
		monitor("parent-a", "child-ended", "romancy.link.child-ended:parent-a")
		monitor("parent-a", "child-watch", "romancy.watch.child-watch:parent-a")
		monitor("parent-live", "child-live-parent", "romancy.link.child-live-parent:parent-live")

		all, err := s.ListLinkedTargets(ctx, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(all))
		for _, link := range all {
			got = append(got, link.WatcherInstanceID+"->"+link.TargetInstanceID)
		}
		want := []string{"parent-a->child-a1", "parent-a->child-a2", "parent-b->child-b1"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("ListLinkedTargets = %v; want %v", got, want)
		}

		onlyA, err := s.ListLinkedTargets(ctx, "parent-a", 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(onlyA) != 2 || onlyA[0].TargetInstanceID != "child-a1" || onlyA[1].TargetInstanceID != "child-a2" {
			t.Fatalf("ListLinkedTargets(parent-a) = %+v; want child-a1, child-a2", onlyA)
		}
		limited, err := s.ListLinkedTargets(ctx, "", 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(limited) != 1 || limited[0].TargetInstanceID != "child-a1" {
			t.Fatalf("ListLinkedTargets(limit 1) = %+v; want only child-a1", limited)
		}
	})
}
