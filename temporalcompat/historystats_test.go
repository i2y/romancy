package temporalcompat_test

import (
	"context"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/temporalcompat"
)

// startStatsRun starts a hand-driven run for the history stats tests.
func startStatsRun(t *testing.T, wfID string) (*env, *handWorker, string) {
	t.Helper()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	return e, h, startLimited(t, e, wfID)
}

// waitForSuspendedRun waits until the run's driver has left the process for
// a wait on its inbox.
func waitForSuspendedRun(t *testing.T, e *env, runID string) {
	t.Helper()
	waitForCondition(t, "the run to suspend", 10*time.Second, func() (bool, error) {
		inst, err := e.app.Storage().GetInstance(context.Background(), runID)
		if err != nil || inst == nil {
			return false, err
		}
		return inst.Status == storage.StatusWaitingForMessage, nil
	})
}

// checkRecordedStats checks the record's stats against the events view()
// reads, as a history read returns them.
func checkRecordedStats(t *testing.T, e *env, wfID, runID string) {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	stats, err := temporalcompat.ReadRecordedRunHistoryStats(ctx, e.frontend, wfID)
	if err != nil {
		t.Fatalf("read the workflow record: %v", err)
	}
	events := collectHistory(t, e.client, wfID, runID)
	wantSize := historyBytes(events)
	wantCount := events[len(events)-1].GetEventId()
	if !stats.Present {
		t.Errorf("the record has no history stats; the history has size %d, count %d", wantSize, wantCount)
		return
	}
	if stats.RunID != runID || stats.StatsRunID != runID {
		t.Errorf("stats run IDs = record %q, stats %q; want %q", stats.RunID, stats.StatsRunID, runID)
	}
	if !stats.Open {
		t.Errorf("the record is not open")
	}
	if stats.Size != wantSize || stats.Count != wantCount {
		t.Errorf("stats = size %d, count %d; the history has size %d, count %d", stats.Size, stats.Count, wantSize, wantCount)
	}
}

// TestRecordedHistoryStatsMatchView records rounds of several kinds, lets
// the run suspend, and compares the record's stats with the history view()
// reads.
func TestRecordedHistoryStatsMatchView(t *testing.T) {
	t.Parallel()

	t.Run("signals", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-signals")
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete the first task: %v", err)
		}
		for _, name := range []string{"first", "second"} {
			if err := h.signal("stats-signals", name); err != nil {
				t.Fatalf("signal %s: %v", name, err)
			}
			if err := h.complete(h.poll(1)); err != nil {
				t.Fatalf("complete the task of signal %s: %v", name, err)
			}
		}
		waitForSuspendedRun(t, e, runID)
		checkRecordedStats(t, e, "stats-signals", runID)
	})

	t.Run("activity", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-activity")
		if err := h.complete(h.poll(1), scheduleActivityCommand("a1", nil)); err != nil {
			t.Fatalf("schedule the activity: %v", err)
		}
		h.completeActivity(h.pollActivity(1).GetTaskToken())
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete the activity outcome's task: %v", err)
		}
		waitForSuspendedRun(t, e, runID)
		checkRecordedStats(t, e, "stats-activity", runID)
	})

	t.Run("timer", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-timer")
		if err := h.complete(h.poll(1), timerCommand("t1", 100*time.Millisecond)); err != nil {
			t.Fatalf("start the timer: %v", err)
		}
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete the timer's task: %v", err)
		}
		waitForSuspendedRun(t, e, runID)
		checkRecordedStats(t, e, "stats-timer", runID)
	})

	t.Run("update", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-update")
		if err := h.complete(h.poll(1)); err != nil {
			t.Fatalf("complete the first task: %v", err)
		}
		upd := h.sendUpdate("stats-update", "u1", nil)
		wt := h.poll(1)
		msgs, cmds := acceptAndComplete(t, wt)
		if _, err := h.respond(wt, &workflowservice.RespondWorkflowTaskCompletedRequest{Messages: msgs, Commands: cmds}); err != nil {
			t.Fatalf("complete the update's task: %v", err)
		}
		if r := receiveWithTimeout(t, upd, "the update"); r.err != nil {
			t.Fatalf("the update: %v", r.err)
		}
		waitForSuspendedRun(t, e, runID)
		checkRecordedStats(t, e, "stats-update", runID)
	})

	t.Run("continue-as-new", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-continue-as-new")
		can := continueAsNewCommand(&commandpb.ContinueAsNewWorkflowExecutionCommandAttributes{})
		if err := h.complete(h.poll(1), can); err != nil {
			t.Fatalf("continue as new: %v", err)
		}
		ctx, cancel := rpcCtx(5 * time.Second)
		stats, err := temporalcompat.ReadRecordedRunHistoryStats(ctx, e.frontend, "stats-continue-as-new")
		cancel()
		if err != nil {
			t.Fatalf("read the workflow record: %v", err)
		}
		if stats.Present {
			t.Errorf("the next run has stats before its first round: %+v", stats)
		}
		wt := h.poll(1)
		nextRunID := wt.GetWorkflowExecution().GetRunId()
		if nextRunID == runID {
			t.Fatalf("the next task is still on run %s", runID)
		}
		if err := h.complete(wt); err != nil {
			t.Fatalf("complete the next run's first task: %v", err)
		}
		waitForSuspendedRun(t, e, nextRunID)
		checkRecordedStats(t, e, "stats-continue-as-new", nextRunID)
	})

	t.Run("reset", func(t *testing.T) {
		e, h, runID := startStatsRun(t, "stats-reset")
		h.poll(1) // the reset point is the first task's started event
		resetRunID, err := h.reset("stats-reset", runID, 3, "stats-reset-1")
		if err != nil {
			t.Fatalf("reset: %v", err)
		}
		terminateAtEnd(t, e, "stats-reset", resetRunID)
		ctx, cancel := rpcCtx(5 * time.Second)
		stats, err := temporalcompat.ReadRecordedRunHistoryStats(ctx, e.frontend, "stats-reset")
		cancel()
		if err != nil {
			t.Fatalf("read the workflow record: %v", err)
		}
		if stats.Present {
			t.Errorf("the reset run has stats before its first round: %+v", stats)
		}
		wt := h.poll(1)
		if got := wt.GetWorkflowExecution().GetRunId(); got != resetRunID {
			t.Fatalf("the task is on run %s, want the reset run %s", got, resetRunID)
		}
		if err := h.complete(wt); err != nil {
			t.Fatalf("complete the reset run's first task: %v", err)
		}
		waitForSuspendedRun(t, e, resetRunID)
		checkRecordedStats(t, e, "stats-reset", resetRunID)
	})
}

// TestHistoryLimitOfSuspendedRunUsesRecordedStats: a signal to a suspended
// run whose record has stats does not read the run's history; with the
// stats cleared, the same check falls back to view() and makes the same
// limit decision.
func TestHistoryLimitOfSuspendedRunUsesRecordedStats(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, historyCountLimit(9), worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "stats-limit-signal"
	runID := startLimited(t, e, wfID)
	if err := h.complete(h.poll(1)); err != nil { // 4 events
		t.Fatalf("complete the first task: %v", err)
	}
	waitForSuspendedRun(t, e, runID)
	checkRecordedStats(t, e, wfID, runID)

	temporalcompat.ResetViewCalls(e.frontend)
	if err := h.signal(wfID, "first"); err != nil { // 4 + 2 <= 9
		t.Fatalf("signal the suspended run: %v", err)
	}
	if got := temporalcompat.ViewCalls(e.frontend); got != 0 {
		t.Errorf("the signal with recorded stats read the history %d times, want 0", got)
	}
	if err := h.complete(h.poll(1)); err != nil { // 8 events
		t.Fatalf("complete the signal's task: %v", err)
	}
	waitForSuspendedRun(t, e, runID)

	ctx, cancel := rpcCtx(5 * time.Second)
	if err := temporalcompat.ClearRecordedRunHistoryStats(ctx, e.frontend, wfID); err != nil {
		cancel()
		t.Fatalf("clear the record's stats: %v", err)
	}
	cancel()
	temporalcompat.ResetViewCalls(e.frontend)
	err := h.signal(wfID, "second") // 8 + 2 > 9
	requireLimitError(t, "the signal without recorded stats", err, reasonHistoryCount)
	if got := temporalcompat.ViewCalls(e.frontend); got == 0 {
		t.Errorf("the signal without recorded stats did not read the history through view")
	}
}
