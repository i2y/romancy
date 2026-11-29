package temporalcompat

import (
	"context"
	"errors"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
)

// A Temporal server checks a run's history before it writes a change to
// the run (UpdateWorkflowExecutionAsActive): past HistorySizeLimitError, in
// the bytes it has persisted, or HistoryCountLimitError, in its next event
// ID less one (with the events the change numbered: those it buffers while
// a workflow task is pending get their IDs later), it discards the change
// and terminates the run instead (forceTerminateWorkflow) as the history
// service, failing a workflow task a worker has with FORCE_CLOSE_COMMAND
// first, and the request that brought the change fails with InvalidArgument
// and the reason. A change that closes the run is written.
//
// Here the requests that change a run check (signals, signal-with-start,
// cancel requests, activity task responses and heartbeats, by task token
// or by ID), once the run's driver in this process took in what came
// before (needsSettling), and so does the driver before it records a
// workflow task's completion or failure. The changes a driver makes by
// itself do not (timers, timeouts, the start of a workflow or activity
// task, a signal or cancel request from another workflow, a child's
// close): the next request or completion terminates the run. Neither does
// the server's mutable state size limit, which has no counterpart here, nor
// are the inputs counted that the driver of another process has not
// recorded yet (the check reads the run's history from the database).

// The reasons of the server's terminate (common.FailureReason...).
const (
	failureReasonHistorySizeExceedsLimit  = "Workflow history size exceeds limit."
	failureReasonHistoryCountExceedsLimit = "Workflow history count exceeds limit."
)

// historyLimit is the reason a change to a run whose history has size bytes
// and count events terminates the run instead, "" when the change is
// written: the server's maxHistorySizeExceeded, then
// maxHistoryCountExceeded.
func (f *Frontend) historyLimit(wfID, runID string, size, count int64) string {
	if size > f.opts.HistorySizeLimitError {
		f.log.Warn("history size exceeds error limit.", "wf", wfID, "run", runID, "history_size", size)
		return failureReasonHistorySizeExceedsLimit
	}
	if size > f.opts.HistorySizeLimitWarn {
		// The server's warning is throttled; this one is quieter.
		f.log.Debug("history size exceeds warn limit.", "wf", wfID, "run", runID, "history_size", size)
	}
	if count > f.opts.HistoryCountLimitError {
		f.log.Warn("history count exceeds error limit.", "wf", wfID, "run", runID, "event_count", count)
		return failureReasonHistoryCountExceedsLimit
	}
	if count > f.opts.HistoryCountLimitWarn {
		f.log.Debug("history count exceeds warn limit.", "wf", wfID, "run", runID, "event_count", count)
	}
	return ""
}

// historyStats is the size and length of a run's history as a Temporal
// server's mutable state has them when a request changes the run
// (ExecutionStats.HistorySize, NextEventID-1), and whether a workflow task
// is pending: from the run's driver when it runs in this process (the
// recorded history and what the server persisted of the task in flight),
// else from the database.
func (f *Frontend) historyStats(ctx context.Context, wfID, runID string) (size, count int64, pending bool, err error) {
	if size, count, pending, ok := f.localHistoryStats(runID); ok {
		return size, count, pending, nil
	}
	v, err := f.view(ctx, wfID, runID)
	if err != nil {
		return 0, 0, false, err
	}
	for _, e := range v.events {
		size += eventBytes(e)
	}
	return size, v.events[len(v.events)-1].GetEventId(), false, nil
}

// localHistoryStats is historyStats for a run whose driver is in this
// process; ok is false when it is not.
func (f *Frontend) localHistoryStats(runID string) (size, count int64, pending, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lr := f.runs[runID]
	if lr == nil {
		return 0, 0, false, false
	}
	it := f.inflight[runID]
	if it == nil {
		return lr.histBytes.Load(), lr.histCount.Load(), false, true
	}
	size, count = it.baseBytes, it.full[it.baseLen-1].GetEventId()
	for _, e := range it.full[it.baseLen:it.persistedEnd()] {
		size += eventBytes(e)
		count = e.GetEventId()
	}
	return size, count, true, true
}

// historyLimitBreach is the verdict of checkHistoryLimit on a request whose
// run is terminated instead (overLimit, after the transaction that
// checked).
type historyLimitBreach struct{ wfID, runID, reason string }

func (b historyLimitBreach) Error() string { return b.reason }

// whenIdle is the number of events a change numbers that a pending
// workflow task would buffer: n when there is none (the change's events
// and the scheduled event of the task it schedules), else none.
func whenIdle(n int64) func(pending bool) int64 {
	return func(pending bool) int64 {
		if pending {
			return 0
		}
		return n
	}
}

// checkHistoryLimit is the server's check for a request that changes
// runID, which numbers adds(pending) events: a historyLimitBreach when the
// run is terminated instead. Unless settled, it asks for errSettleFirst
// when the run's history may not show what came before (needsSettling).
func (f *Frontend) checkHistoryLimit(ctx context.Context, wfID, runID string, adds func(pending bool) int64, settled bool) error {
	if !settled && f.needsSettling(ctx, runID) {
		return errSettleFirst{runID: runID}
	}
	size, count, pending, err := f.historyStats(ctx, wfID, runID)
	if err != nil {
		return err
	}
	if reason := f.historyLimit(wfID, runID, size, count+adds(pending)); reason != "" {
		return historyLimitBreach{wfID: wfID, runID: runID, reason: reason}
	}
	return nil
}

// errSettleFirst is checkHistoryLimit's request to check again once the
// run's driver took in what came before (settledFor): a Temporal server
// writes each change before the next request's check, and the inputs this
// process published before may not be in the driver's history yet.
type errSettleFirst struct{ runID string }

func (e errSettleFirst) Error() string { return "temporalcompat: settle " + e.runID + " first" }

// needsSettling reports whether the history limit check of runID waits
// for the run's driver in this process first (errSettleFirst): a run about
// to get one here (startingHere), a driver that has not waited yet (it
// replays, or builds its first task) or that has not taken in a response it
// answered (whose commands add any number of events), and one whose inputs
// not taken in yet could take the run past a limit. Each such input (an
// inbox message, an activity outcome) came in one request of at most
// maxRequestBytes and adds at most inputEvents events, or, for an activity
// outcome, two requests' bytes: its closing event and its started event,
// which carries the failure of the attempt before.
func (f *Frontend) needsSettling(ctx context.Context, runID string) bool {
	lr := f.local(runID)
	if lr == nil {
		starting, err := f.startingHere(ctx, runID)
		return err == nil && starting
	}
	s, want := lr.rest.Load(), lr.wants()
	switch {
	case s == nil:
		return true
	case lr.settled(want):
		return false
	case s.answers < want.answers:
		return true
	}
	n := max(want.pokes-s.pokes, 0) + max(want.outcomes-s.outcomes, 0)
	size, count, _, _ := f.localHistoryStats(runID)
	// The inputs' events, the scheduled event of the task that delivers
	// them, and what the change itself numbers (at most closingAttempt's).
	return size+n*maxInputBytes > f.opts.HistorySizeLimitError ||
		count+n*inputEvents+1+closingAttempt(false) > f.opts.HistoryCountLimitError
}

const (
	// inputEvents is the most events one input adds (needsSettling): an
	// activity's started and closing events.
	inputEvents = 2
	// maxInputBytes is the most bytes one input adds to a history
	// (needsSettling): an activity outcome's closing event and its started
	// event, each at most a request, and their fixed fields.
	maxInputBytes = 2*maxRequestBytes + 16<<10
)

// settledFor runs fn, which checks a history limit (checkHistoryLimit), and
// once more after the run's driver took in what came before (awaitSettled)
// when the check asked for that, outside fn's transaction.
func (f *Frontend) settledFor(ctx context.Context, fn func(settled bool) error) error {
	err := fn(false)
	var settle errSettleFirst
	if errors.As(err, &settle) {
		f.awaitSettled(ctx, settle.runID)
		err = fn(true)
	}
	return err
}

// overLimit terminates the run of a historyLimitBreach, as the history
// service, and is the request's error then (the server's
// ErrHistorySizeExceedsLimit, ErrHistoryCountExceedsLimit). Other errors,
// and nil, pass.
func (f *Frontend) overLimit(ctx context.Context, err error) error {
	var breach historyLimitBreach
	if !errors.As(err, &breach) {
		return err
	}
	exec := &commonpb.WorkflowExecution{WorkflowId: breach.wfID, RunId: breach.runID}
	if _, err := f.terminateRun(ctx, exec, "", breach.reason, identityHistoryService, nil, nil); err != nil {
		return err
	}
	f.log.Warn("execution terminated: its history is past the limit", "wf", breach.wfID, "run", breach.runID, "reason", breach.reason)
	return serviceerror.NewInvalidArgument(breach.reason)
}

// terminateRun terminates the open run exec names (of the chain that
// starts with first, when that is given) while its driver holds still
// (withFrozen, terminateIn), and is the run's ID.
func (f *Frontend) terminateRun(ctx context.Context, exec *commonpb.WorkflowExecution, first, reason, identity string, details *commonpb.Payloads, links []*commonpb.Link) (runID string, err error) {
	exec = chainRun(exec, first)
	err = f.withFrozen(ctx, f.openRunID(ctx, exec), func(ctx context.Context) error {
		return f.inTx(ctx, func(tx context.Context) error {
			rec, version, err := f.openRun(tx, exec)
			if err != nil {
				return err
			}
			if first != "" && rec.FirstRunID != first {
				return errNotInChain()
			}
			if err := f.terminateIn(tx, rec, reason, identity, details, links); err != nil {
				return err
			}
			rec.Open, rec.Status = false, statusTerminated
			runID = rec.RunID
			return writeRecord(tx, f.app.Storage(), wfPath(f.opts.Namespace, rec.WorkflowID), rec, version)
		})
	})
	return runID, err
}

// activityHistoryLimit is the history limit check of a response to the
// attempt it, which numbers adds(pending) events.
func (f *Frontend) activityHistoryLimit(ctx context.Context, it *atItem, adds func(pending bool) int64) error {
	wfID, runID := tokenWorkflowIDs([]byte(it.token))
	return f.requestHistoryLimit(ctx, wfID, runID, adds)
}

// requestHistoryLimit is the history limit check of a request that
// changes runID outside a transaction (checkHistoryLimit, overLimit).
func (f *Frontend) requestHistoryLimit(ctx context.Context, wfID, runID string, adds func(pending bool) int64) error {
	return f.overLimit(ctx, f.settledFor(ctx, func(settled bool) error {
		return f.checkHistoryLimit(ctx, wfID, runID, adds, settled)
	}))
}

// closingAttempt is what an attempt's end numbers when no workflow task is
// pending: its started event, the event that closes the activity, and the
// scheduled event of the task that delivers it.
var closingAttempt = whenIdle(3)

// failedAttempt is what the attempt it numbers when it fails with f: none
// when the activity retries (activityRetry), else as closingAttempt.
func failedAttempt(it *atItem, f *failurepb.Failure) func(pending bool) int64 {
	attrs := &historypb.ActivityTaskScheduledEventAttributes{
		RetryPolicy: it.resp.GetRetryPolicy(), ScheduleToCloseTimeout: it.resp.GetScheduleToCloseTimeout(),
	}
	it.mu.Lock()
	cancelRequested := it.cancelReq
	it.mu.Unlock()
	_, state := activityRetry(attrs, it.resp.GetScheduledTime().AsTime(), time.Now(), f, it.resp.GetAttempt(), cancelRequested)
	if state == enumspb.RETRY_STATE_IN_PROGRESS {
		return whenIdle(0)
	}
	return closingAttempt
}

// completionOverLimit is the server's history limit check of a workflow
// task's completion that leaves the run open, or of its failure, whose
// events end with event last: the reason the run is terminated instead, ""
// when the completion is written. The size is what the server persisted before it (the
// recorded history and the task's events, but those of a transient attempt
// or a speculative task); the count has the completion's events, and the
// inputs that came meanwhile with the scheduled event of the task that
// delivers them, which the server numbers then (AddWorkflowTaskScheduledEvent
// flushes its buffer). newTask is a next task the completion schedules
// without inputs.
func (r *run) completionOverLimit(b *wtBuild, speculative bool, last int64, newTask bool) (string, error) {
	size := r.histBytes
	if r.wtAttempt == 1 && !speculative {
		for _, e := range b.events {
			size += eventBytes(e)
		}
	} else if r.wtAttempt > 1 {
		for _, e := range b.events[:len(b.carry)+len(b.late)] {
			size += eventBytes(e)
		}
	}
	count := last
	// The inbox is read only when the inputs could take the count past
	// the limit: no more than the server buffers wait (bufferFull).
	bound := int64(r.f.opts.MaximumBufferedEventsBatch)
	if newTask || bound < 0 || last+1+bound > r.f.opts.HistoryCountLimitError {
		n, err := r.newInputs(false)
		if err != nil {
			return "", err
		}
		if n > 0 || newTask {
			count += int64(n) + 1
		}
	}
	return r.f.historyLimit(r.wfID, r.runID, size, count), nil
}

// forceTerminate is the server's forceTerminateWorkflow for a completion
// of the task in flight past a history limit: the completion is not
// written; the task fails with FORCE_CLOSE_COMMAND, the inputs that came
// meanwhile follow (TerminateWorkflow), then the run's terminated event, by
// the history service. forceTerminateWorkflow clears the run's mutable
// state first: the queries its registry holds fail with
// ErrBufferedQueryCleared.
func (r *run) forceTerminate(b *wtBuild, speculative bool, reason string) error {
	r.log.Warn("workflow task completion past the history limit: the run is terminated", "reason", reason)
	r.f.forgetSticky(r.runID)
	r.f.clearQueries(r.runID)
	evs, err := r.forceClosed(b, true, speculative)
	if err != nil {
		return err
	}
	term := newEvent(time.Now(), &historypb.WorkflowExecutionTerminatedEventAttributes{
		Reason: reason, Identity: identityHistoryService,
	})
	term.EventId = r.nextID
	if len(evs) > 0 {
		term.EventId = evs[len(evs)-1].EventId + 1
	}
	_, err = r.record(append(evs, term), "", &closeSpec{Status: statusTerminated}, nil, nil)
	return err
}
