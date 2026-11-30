package temporalcompat

import (
	"context"
	"fmt"
	"math"
	"time"

	"go.temporal.io/api/workflowservice/v1"
)

// SetBeforeCloseRound makes the frontend call fn just before it records a
// round that closes a run: after its own check of the inbox, before the
// check under the workflow ID's lock.
func SetBeforeCloseRound(f *Frontend, fn func(wfID string)) { f.beforeCloseRound = fn }

// SetBeforeWake makes the frontend call fn when it wakes a run for a
// message put into its inbox, after the commit.
func SetBeforeWake(f *Frontend, fn func(runID string)) { f.beforeWake = fn }

// BufferedQueries is how many queries the query registry of run runID
// holds.
func BufferedQueries(f *Frontend, runID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries[runID])
}

// SetBeforeAttemptRecorded makes the frontend call fn once an activity
// attempt ended, before the run records how.
func SetBeforeAttemptRecorded(f *Frontend, fn func(activityID string, attempt int32)) {
	f.beforeAttemptRecorded = fn
}

// SetWorkflowIDReuseMinimalInterval changes the frontend's
// Options.WorkflowIDReuseMinimalInterval, none when d is not positive (a
// Temporal server's dynamic config: 0 is none), and returns a func that
// restores it.
func SetWorkflowIDReuseMinimalInterval(f *Frontend, d time.Duration) func() {
	old := f.reuseInterval.Swap(int64(d))
	return func() { f.reuseInterval.Store(old) }
}

// SetMaxTotalUpdates changes Options.MaxTotalUpdates, as a Temporal
// server's dynamic config (0 turns the limit off).
func SetMaxTotalUpdates(f *Frontend, n int) func() {
	old := f.maxTotalUpdates.Swap(int64(cmpOrOff(n)))
	return func() { f.maxTotalUpdates.Store(old) }
}

// SetMaxInFlightUpdates changes Options.MaxInFlightUpdates, as a Temporal
// server's dynamic config (0 turns the limit off).
func SetMaxInFlightUpdates(f *Frontend, n int) func() {
	old := f.maxInFlightUpdates.Swap(int64(cmpOrOff(n)))
	return func() { f.maxInFlightUpdates.Store(old) }
}

// SetMaxInFlightUpdatePayloads changes Options.MaxInFlightUpdatePayloads,
// as a Temporal server's dynamic config (0 turns the limit off).
func SetMaxInFlightUpdatePayloads(f *Frontend, n int) func() {
	old := f.maxUpdatePayloads.Swap(int64(cmpOrOff(n)))
	return func() { f.maxUpdatePayloads.Store(old) }
}

// SetMaxTotalUpdatesSuggestContinueAsNew changes
// Options.MaxTotalUpdatesSuggestContinueAsNew, as a Temporal server's
// dynamic config (0 turns the suggestion off).
func SetMaxTotalUpdatesSuggestContinueAsNew(f *Frontend, share float64) func() {
	if share == 0 {
		share = -1
	}
	old := f.suggestUpdatesShare.Swap(math.Float64bits(share))
	return func() { f.suggestUpdatesShare.Store(old) }
}

// SetHistorySizeSuggestContinueAsNew changes
// Options.HistorySizeSuggestContinueAsNew, as a Temporal server's dynamic
// config: the tasks that start from then on use it.
func SetHistorySizeSuggestContinueAsNew(f *Frontend, n int64) func() {
	old := f.suggestSize.Swap(n)
	return func() { f.suggestSize.Store(old) }
}

// cmpOrOff is a dynamic config's limit as an option: 0 is off (-1).
func cmpOrOff(n int) int {
	if n == 0 {
		return -1
	}
	return n
}

// SetEnableRequestIdRefLinks changes Options.EnableRequestIdRefLinks, as a
// Temporal server's dynamic config.
func SetEnableRequestIdRefLinks(f *Frontend, on bool) func() {
	old := f.requestIDRefLinks.Swap(on)
	return func() { f.requestIDRefLinks.Store(old) }
}

// SetScheduleRecur makes the frontend's schedule instances recur after
// after steps when their next wakeup is far, and after most steps in any
// case.
func SetScheduleRecur(f *Frontend, after, most int32) {
	f.schedRecurAfter.Store(after)
	f.schedRecurMax.Store(most)
}

// ScheduleInstanceID is the romancy instance that runs a schedule.
func ScheduleInstanceID(ctx context.Context, f *Frontend, scheduleID string) (string, error) {
	rec, err := readRecord[schedRecord](ctx, f.app.Storage(), schedPath(f.opts.Namespace, scheduleID))
	if err != nil || rec == nil {
		return "", err
	}
	return rec.InstanceID, nil
}

// SkewScheduleClock shifts the clock that schedule steps and changes go by.
func SkewScheduleClock(f *Frontend, d time.Duration) { f.schedSkew.Store(int64(d)) }

// WakeSchedule puts a wake message in a schedule instance's inbox.
func WakeSchedule(ctx context.Context, f *Frontend, scheduleID string) error {
	id, err := ScheduleInstanceID(ctx, f, scheduleID)
	if err != nil {
		return err
	}
	f.wakeSchedule(id)
	return nil
}

// AdmitUpdate admits an update as UpdateWorkflowExecution does, without
// waiting for it (a Temporal server refuses the wait stage ADMITTED).
func AdmitUpdate(ctx context.Context, f *Frontend, req *workflowservice.UpdateWorkflowExecutionRequest) error {
	if err := validateUpdate(req); err != nil {
		return err
	}
	_, err := f.admitUpdate(ctx, req)
	return err
}

// RecordedRunHistoryStats is what the workflow ID's record says of its
// current run's history: its stats (Present) and the run they are of.
type RecordedRunHistoryStats struct {
	RunID      string
	StatsRunID string
	Size       int64
	Count      int64
	Open       bool
	Present    bool
}

// ReadRecordedRunHistoryStats reads the history stats of the workflow ID's
// record (wfRecord.Stats).
func ReadRecordedRunHistoryStats(ctx context.Context, f *Frontend, wfID string) (RecordedRunHistoryStats, error) {
	rec, err := readRecord[wfRecord](ctx, f.app.Storage(), wfPath(f.opts.Namespace, wfID))
	if err != nil {
		return RecordedRunHistoryStats{}, err
	}
	if rec == nil {
		return RecordedRunHistoryStats{}, fmt.Errorf("no record of workflow ID %s", wfID)
	}
	out := RecordedRunHistoryStats{RunID: rec.RunID, Open: rec.Open}
	if s := rec.Stats; s != nil {
		out.StatsRunID, out.Size, out.Count, out.Present = s.RunID, s.Size, s.Count, true
	}
	return out, nil
}

// ClearRecordedRunHistoryStats removes the history stats of the workflow
// ID's record, as before the current run's first round.
func ClearRecordedRunHistoryStats(ctx context.Context, f *Frontend, wfID string) error {
	st := f.app.Storage()
	path := wfPath(f.opts.Namespace, wfID)
	return f.inTx(ctx, func(tx context.Context) error {
		rec, version, err := lockRecord[wfRecord](tx, st, path)
		if err != nil {
			return err
		}
		if rec == nil {
			return fmt.Errorf("no record of workflow ID %s", wfID)
		}
		rec.Stats = nil
		return writeRecord(tx, st, path, rec, version)
	})
}

// ViewCalls is how often the frontend read a run through view.
func ViewCalls(f *Frontend) int64 { return f.viewCalls.Load() }

// ResetViewCalls starts the count of view reads over.
func ResetViewCalls(f *Frontend) { f.viewCalls.Store(0) }
