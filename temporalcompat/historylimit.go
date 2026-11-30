package temporalcompat

import (
	"context"
	"errors"
	"slices"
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
// or by ID, and the start of an activity task), once the run's driver in
// this process took in what came before (needsSettling). The driver checks
// the changes it makes: a workflow task's completion or failure, its start
// and its timeouts, and the inputs it makes by itself (madeHere: timers
// that fire, activity attempts that time out, children that close, signals
// and cancel requests from other workflows and parent close policies)
// while the run waits with no task (checkIdle) or before a worker takes
// the task (checkLate). Not checked: those inputs while a worker has the
// task, which the server buffers, so that their check counts nothing new
// (the started event's bytes aside); the outcomes of commands that reach
// other executions (a child's start, a signal or cancel request the run
// sent), which the server writes each in its own change after the round's,
// and inputs that came while the round's task ran (the round's change
// flushed them); the server's mutable state size limit, which has no
// counterpart here. Nor are the inputs counted that the driver of another
// process has not recorded yet (the record's stats are of its last recorded
// round).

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
// else from the workflow ID's record after the run's last recorded round,
// or from the database before the run's first round.
func (f *Frontend) historyStats(ctx context.Context, wfID, runID string) (size, count int64, pending bool, err error) {
	if size, count, pending, ok := f.localHistoryStats(runID); ok {
		return size, count, pending, nil
	}
	st := f.app.Storage()
	rec, err := readRecord[wfRecord](ctx, st, wfPath(f.opts.Namespace, wfID))
	if err != nil {
		return 0, 0, false, err
	}
	if rec != nil && rec.Open && rec.RunID == runID && rec.Stats != nil && rec.Stats.RunID == runID {
		return rec.Stats.Size, rec.Stats.Count, false, nil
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

// errLimitTerminated is how the driver reports that it terminated the run
// past a history limit (limitTerminate): the run is closed.
var errLimitTerminated = errors.New("temporalcompat: the run was terminated past a history limit")

// changeOverLimit is the server's history limit check
// (UpdateWorkflowExecutionAsActive) of a change the driver makes: the
// reason the run is terminated instead, "" when the change is made.
// written are the events the server wrote since the recorded history
// before the change, and adds the events the change numbers before the
// check.
func (r *run) changeOverLimit(written []*historypb.HistoryEvent, adds int64) string {
	size, count := r.histBytes, r.nextID-1
	for _, e := range written {
		size += eventBytes(e)
		count = e.GetEventId()
	}
	return r.f.historyLimit(r.wfID, r.runID, size, count+adds)
}

// checkMade is the server's history limit check (changeOverLimit) of each
// change among inputs that the driver made by itself (madeHere), in order:
// written(prior) is what the server wrote before a change, prior the inputs
// ahead of it. While idle, a change that needs a task when none is
// scheduled schedules one: the check counts its events, which the task's
// scheduled event flushes, and that event; other changes number theirs
// after the check. It returns the first change past a limit, inputs[i:j],
// and the reason, "" when none is.
func (r *run) checkMade(inputs []*historypb.HistoryEvent, written func(prior []*historypb.HistoryEvent) []*historypb.HistoryEvent, idle bool) (i, j int, reason string) {
	for i = 0; i < len(inputs); i = j {
		n := r.changes[inputs[i]]
		j = i + 1
		for n != 0 && j < len(inputs) && r.changes[inputs[j]] == n {
			j++
		}
		if n == 0 {
			continue
		}
		before := written(inputs[:i])
		adds := int64(0)
		scheduled := len(before) > 0 && before[len(before)-1].GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED
		if idle && !r.inBackoff && !scheduled && r.needsTask(inputs[i:j]) {
			adds = int64(j-i) + 1
		}
		if reason = r.changeOverLimit(before, adds); reason != "" {
			return i, j, reason
		}
	}
	return 0, 0, ""
}

// checkIdle checks the changes the driver made by itself among the inputs
// collect took from index from on (checkMade), while the run waits with no
// workflow task. Past a limit, the run is terminated (limitTerminate) with
// what the server wrote before the change (idleRound) and the inputs
// requests brought.
func (r *run) checkIdle(inputs []*historypb.HistoryEvent, from int) error {
	if !r.idleChecks {
		return nil
	}
	written := func(prior []*historypb.HistoryEvent) []*historypb.HistoryEvent {
		return r.idleRound(append(slices.Clone(inputs[:from]), prior...))
	}
	i, j, reason := r.checkMade(inputs[from:], written, true)
	if reason == "" {
		return nil
	}
	kept, err := r.requested(inputs[from+j:])
	if err != nil {
		return err
	}
	return r.limitTerminate(written(append(slices.Clone(inputs[from:from+i]), kept...)), reason)
}

// checkLate is checkMade for inputs that came before a worker took task b
// (addLate): with the task scheduled, a change numbers its events after the
// check. Past a limit, the run is terminated with the task's written
// events, the inputs ahead of the change and those requests brought.
func (r *run) checkLate(b *wtBuild, inputs []*historypb.HistoryEvent) error {
	task := r.forceClosedTask(b, false, b.speculative && len(b.late) == 0)
	written := func(prior []*historypb.HistoryEvent) []*historypb.HistoryEvent { return r.withInputs(task, prior) }
	i, j, reason := r.checkMade(inputs, written, false)
	if reason == "" {
		return nil
	}
	kept, err := r.requested(inputs[j:])
	if err != nil {
		return err
	}
	return r.limitTerminate(written(append(slices.Clone(inputs[:i]), kept...)), reason)
}

// requested are the inputs among rest, and among those there are now, that
// requests brought: a run terminated past a limit writes them, which their
// requests let in, but not the changes the driver would make by itself
// after the one past the limit.
func (r *run) requested(rest []*historypb.HistoryEvent) ([]*historypb.HistoryEvent, error) {
	more, err := r.inputsNow()
	kept := slices.DeleteFunc(append(slices.Clone(rest), more...), func(e *historypb.HistoryEvent) bool { return r.changes[e] != 0 })
	return kept, err
}

// startOverLimit is the server's history limit check of task b's start
// (RecordWorkflowTaskStarted): the reason the run is terminated instead,
// and the poll goes on without the task (matching drops it); "" when the
// worker gets it. The size is the history's before the start (the started
// event's HistorySizeBytes); the count has what the start writes: a first
// attempt's started event, and the scheduled event of a transient attempt
// that inputs reached (takeTask). A speculative task's start is not
// checked: the server does not persist it.
func (r *run) startOverLimit(b *wtBuild) string {
	if b.speculative && len(b.late) == 0 {
		return ""
	}
	count := b.started.GetEventId()
	if r.wtAttempt > 1 && len(b.late) == 0 {
		count = b.sched.GetEventId() - 1 // a transient attempt writes neither
	}
	return r.f.historyLimit(r.wfID, r.runID, b.started.GetWorkflowTaskStartedEventAttributes().GetHistorySizeBytes(), count)
}

// terminateUntaken terminates the run past a history limit at a change to
// task b, which no worker took (its start, its schedule-to-start timeout):
// the task's written events stay, without a started event, then what came
// meanwhile (forceClosed). It returns errLimitTerminated.
func (r *run) terminateUntaken(b *wtBuild, reason string) error {
	if err := r.forceTerminate(b, false, b.speculative && len(b.late) == 0, reason); err != nil {
		return err
	}
	return errLimitTerminated
}

// limitTerminate is the server's forceTerminateWorkflow for a change the
// driver made by itself past a history limit: the change is discarded;
// round, what the server wrote before it and the inputs requests brought,
// is written, then the run's terminated event. It returns
// errLimitTerminated.
func (r *run) limitTerminate(round []*historypb.HistoryEvent, reason string) error {
	r.log.Warn("a change past the history limit: the run is terminated instead", "reason", reason)
	if err := r.serverTerminate(round, reason); err != nil {
		return err
	}
	return errLimitTerminated
}

// serverTerminate records round, then the run's terminated event by the
// history service, as forceTerminateWorkflow writes it: clearing the run's
// mutable state first fails the queries its registry holds with
// ErrBufferedQueryCleared.
func (r *run) serverTerminate(round []*historypb.HistoryEvent, reason string) error {
	r.f.forgetSticky(r.runID)
	r.f.clearQueries(r.runID)
	term := newEvent(time.Now(), &historypb.WorkflowExecutionTerminatedEventAttributes{
		Reason: reason, Identity: identityHistoryService,
	})
	term.EventId = r.nextID
	if len(round) > 0 {
		term.EventId = round[len(round)-1].EventId + 1
	}
	_, err := r.record(append(slices.Clone(round), term), "", &closeSpec{Status: statusTerminated}, nil, nil)
	return err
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
// without inputs, and inline a next task that goes to the worker in the
// response (ReturnNewWorkflowTask), whose started event the server writes
// before the check too.
func (r *run) completionOverLimit(b *wtBuild, speculative bool, last int64, newTask, inline bool) (string, error) {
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
	task := int64(1) // a next task's scheduled event, and its started event inline
	if inline {
		task = 2
	}
	// The inbox is read only when the inputs could take the count past
	// the limit: no more than the server buffers wait (bufferFull).
	bound := int64(r.f.opts.MaximumBufferedEventsBatch)
	if newTask || bound < 0 || last+task+bound > r.f.opts.HistoryCountLimitError {
		n, err := r.newInputs(false)
		if err != nil {
			return "", err
		}
		if n > 0 || newTask {
			count += int64(n) + task
		}
	}
	return r.f.historyLimit(r.wfID, r.runID, size, count), nil
}

// forceTerminate is the server's forceTerminateWorkflow for a change to
// task b past a history limit (its completion, failure, timeouts or
// start): the change is not written; a task a worker took (taken) fails
// with FORCE_CLOSE_COMMAND, the inputs that came meanwhile follow
// (TerminateWorkflow), then the run's terminated event (serverTerminate).
func (r *run) forceTerminate(b *wtBuild, taken, speculative bool, reason string) error {
	r.log.Warn("a change to the workflow task past the history limit: the run is terminated instead", "reason", reason)
	evs, err := r.forceClosed(b, taken, speculative)
	if err != nil {
		return err
	}
	return r.serverTerminate(evs, reason)
}
