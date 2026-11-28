package temporalcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/retry"
)

// StartInput is the romancy input of a Temporal run. The romancy instance
// ID is the run ID.
type StartInput struct {
	Namespace  string          `json:"namespace"`
	WorkflowID string          `json:"workflow_id"`
	RunID      string          `json:"run_id"`
	Attrs      json.RawMessage `json:"attrs"`            // protojson WorkflowExecutionStartedEventAttributes: event 1
	StartTime  time.Time       `json:"start_time"`       // event 1's time
	Signal     *InboxMessage   `json:"signal,omitempty"` // SignalWithStart: delivered in the first task
}

// Output is the romancy output of a Temporal run.
type Output struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"` // protojson Payloads
}

// Round is the record of one workflow task (round:<k>).
type Round struct {
	K        int             `json:"k"`
	Receives int             `json:"receives"` // Receive calls on the inbox since the previous round
	History  json.RawMessage `json:"history"`  // protojson History: the events the round added
	// Unhandled marks the round recorded instead of a closing one because
	// a message reached the inbox first (roundInput.Unhandled).
	Unhandled bool `json:"unhandled,omitempty"`
	// Sticky is the sticky queue the worker that completed the task asked
	// for (empty when the task failed or timed out). The next
	// WorkflowTaskScheduled names it even when this process cannot reach the
	// queue, as on a Temporal server.
	Sticky string `json:"sticky,omitempty"`
	// Inbox is the ID of the last inbox message the run had taken.
	Inbox int64 `json:"inbox,omitempty"`
}

// InboxMessage is what the per-execution inbox (a direct channel) carries.
type InboxMessage struct {
	Kind     string          `json:"kind"` // signal | cancel
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Header   json.RawMessage `json:"header,omitempty"`
	Identity string          `json:"identity,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

// roundInput is what recording a round needs besides the round itself.
// Only the round that recordRound returns is recorded.
type roundInput struct {
	Round      Round  `json:"round"`
	Namespace  string `json:"namespace"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
	// Close is set when the round closes the run.
	Close *closeSpec `json:"close,omitempty"`
	// Unhandled is recorded instead of a closing round when a message
	// waits in the inbox: the task fails with UNHANDLED_COMMAND, as on a
	// Temporal server, and a new task delivers the message.
	Unhandled *Round `json:"unhandled,omitempty"`
}

// closeSpec is how a round closes its run.
type closeSpec struct {
	Status        string      `json:"status"`
	At            time.Time   `json:"at"`
	HistoryLength int64       `json:"history_length"`
	Next          *StartInput `json:"next,omitempty"` // continue-as-new, a retry, the next cron run
}

// roundActivity records a round. Its body takes the workflow ID's record
// lock in the transaction that records the round (registry.go): a terminate
// or a newer run stops it, and a closing round sees every signal accepted
// before it. A write conflict runs the body again (romancy restarts SQLite
// write conflicts; the retry policy below covers the rest); every other
// error aborts the run, so a failure is never recorded in place of a round.
var roundActivity = romancy.DefineActivity("temporal_round", recordRound,
	romancy.WithRetryPolicy[roundInput, Round](&retry.Policy{
		MaxAttempts: 1000, InitialInterval: 5 * time.Millisecond, Multiplier: 1.5, MaxInterval: 200 * time.Millisecond,
	}))

func recordRound(ctx context.Context, in roundInput) (Round, error) {
	abort := func(err error) error {
		if storage.IsWriteConflict(err) || errors.Is(err, storage.ErrFSConflict) || errors.Is(err, errRetryTx) {
			return err
		}
		return fmt.Errorf("record round %d: %v: %w", in.Round.K, err, romancy.ErrRunAborted)
	}
	wctx := romancy.GetWorkflowContext(ctx)
	if wctx == nil {
		return Round{}, abort(errors.New("no workflow context"))
	}
	st := wctx.Storage()
	path := wfPath(in.Namespace, in.WorkflowID)
	rec, version, err := lockRecord[wfRecord](ctx, st, path)
	if err != nil {
		return Round{}, abort(err)
	}
	if rec == nil || rec.RunID != in.RunID || !rec.Open {
		return Round{}, fmt.Errorf("run %s is no longer the open run of %s: %w", in.RunID, in.WorkflowID, romancy.ErrRunAborted)
	}
	if in.Unhandled != nil {
		pending, err := st.GetPendingChannelMessagesForInstance(ctx, in.RunID, inboxChannel(in.RunID))
		if err != nil {
			return Round{}, abort(err)
		}
		if len(pending) > 0 {
			return *in.Unhandled, writeInbox(ctx, st, path, rec, version, in.Unhandled.Inbox)
		}
	}
	events, err := decodeEvents(in.Round.History)
	if err != nil {
		return Round{}, abort(err)
	}
	if err := upsertRunAttributes(ctx, st, in.Namespace, in.RunID, events); err != nil {
		return Round{}, abort(err)
	}
	if c := in.Close; c != nil {
		if err := closeRun(ctx, st, in.Namespace, in.RunID, c.Status, c.At, c.HistoryLength); err != nil {
			return Round{}, abort(err)
		}
		if c.Next != nil {
			attrs := &historypb.WorkflowExecutionStartedEventAttributes{}
			if err := decodeInto(c.Next.Attrs, attrs); err != nil {
				return Round{}, abort(err)
			}
			if err := createRun(ctx, st, newRun{in: *c.Next, attrs: attrs}); err != nil {
				return Round{}, abort(err)
			}
			rec.RunID, rec.Open, rec.Status, rec.RequestID, rec.Inbox = c.Next.RunID, true, statusRunning, "", 0
		} else {
			rec.Open, rec.Status = false, c.Status
		}
		if err := writeRecord(ctx, st, path, rec, version); err != nil {
			return Round{}, abort(err)
		}
		return in.Round, nil
	}
	if err := writeInbox(ctx, st, path, rec, version, in.Round.Inbox); err != nil {
		return Round{}, abort(err)
	}
	return in.Round, nil
}

// writeInbox advances the workflow ID record's last recorded inbox message
// (wfRecord.Inbox), in the transaction that holds its lock.
func writeInbox(tx context.Context, st storage.Storage, path string, rec *wfRecord, version, inbox int64) error {
	if inbox <= rec.Inbox {
		return nil
	}
	rec.Inbox = inbox
	return writeRecord(tx, st, path, rec, version)
}

// wtRetry records that attempt 2 or later of a workflow task was handed
// out. Such an attempt is not in the history until it completes (Temporal
// keeps no event for a transient attempt but keeps the count), so without
// the record an attempt lost with its process would be handed out again
// under the same number.
type wtRetry struct {
	Next int32 `json:"next"` // the attempt after this one
}

var wtRetryActivity = romancy.DefineActivity("temporal_wt_retry",
	func(_ context.Context, w wtRetry) (wtRetry, error) { return w, nil })

func wtRetryID(round int, attempt int32) string { return fmt.Sprintf("wtretry:%d:%d", round, attempt) }

func roundID(k int) string          { return fmt.Sprintf("round:%d", k) }
func receiveID(n int) string        { return fmt.Sprintf("receive_%s:%d", Inbox, n) }
func inboxChannel(id string) string { return Inbox + ":" + id }

func errHistory(f string, a ...any) error {
	return fmt.Errorf("history inconsistent: "+f+": %w", append(a, romancy.ErrRunAborted)...)
}

// actState is a scheduled activity that has not closed.
type actState struct {
	sched           int64
	attrs           *historypb.ActivityTaskScheduledEventAttributes
	scheduledAt     time.Time
	cancelRequested bool
	cancelEventID   int64
	running         bool // its goroutine runs (until the run takes its outcome)
	delivered       bool // its close events wait in r.carry
	cancelCh        chan struct{}
	cancelOnce      sync.Once

	mu         sync.Mutex
	cur        *atItem // the attempt handed out or queued
	curQ       *queue[*atItem]
	finished   bool // the goroutine has its outcome
	notStarted bool // canceled before an attempt started
}

func (a *actState) signalCancel() { a.cancelOnce.Do(func() { close(a.cancelCh) }) }

type timerState struct {
	id        string
	startedID int64
	deadline  time.Time
	fired     bool // its TimerFired waits in r.carry
}

type actDone struct {
	a   *actState
	fin finalOutcome
	err error
}

type run struct {
	f     *Frontend
	ctx   *romancy.WorkflowContext
	s     storage.Storage
	in    StartInput
	attrs *historypb.WorkflowExecutionStartedEventAttributes // event 1
	log   *slog.Logger
	ns    string
	wfID  string
	runID string
	queue string
	local *localRun // this process's entry for the run

	// deadline is when the run times out (zero: never). expires reports
	// whether it is the execution timeout, after which nothing retries.
	deadline time.Time
	expires  bool

	history     []*historypb.HistoryEvent // recorded events
	nextID      int64
	lastStarted int64 // started event ID of the last completed workflow task
	k           int   // rounds recorded
	receives    int   // Receive calls on the inbox in this run
	inboxSeq    int64 // ID of the last inbox message taken
	sinceRound  int   // of which after the last recorded round

	carry           []*historypb.HistoryEvent // inputs taken but not recorded yet (no IDs)
	wtAttempt       int32
	schedAtt        int32  // attempt of the last WorkflowTaskScheduled
	schedSticky     bool   // whether that task named a sticky queue
	lastSticky      string // the sticky queue the last recorded round asked for
	forceTask       bool
	cancelRequested bool
	acts            map[int64]*actState
	live            map[*actState]struct{} // goroutines whose outcome the run has not taken
	timers          map[string]*timerState
	closeEvent      *historypb.HistoryEvent

	done     chan actDone
	closedCh chan struct{}
	wg       sync.WaitGroup
}

func (f *Frontend) run(ctx *romancy.WorkflowContext, in StartInput) (Output, error) {
	attrs := &historypb.WorkflowExecutionStartedEventAttributes{}
	if err := decodeInto(in.Attrs, attrs); err != nil {
		return Output{}, fmt.Errorf("decode start attributes: %w", err)
	}
	r := &run{
		f: f, ctx: ctx, s: ctx.Storage(), in: in, attrs: attrs,
		ns: in.Namespace, wfID: in.WorkflowID, runID: ctx.InstanceID(), queue: attrs.GetTaskQueue().GetName(),
		log:       f.log.With("wf", in.WorkflowID, "run", shortID(ctx.InstanceID())),
		nextID:    2,
		wtAttempt: 1,
		acts:      map[int64]*actState{},
		live:      map[*actState]struct{}{},
		timers:    map[string]*timerState{},
		done:      make(chan actDone, 64),
		closedCh:  make(chan struct{}),
	}
	r.deadline, r.expires = runDeadline(in, attrs)
	local, release := f.register(r.runID)
	defer release()
	r.local = local
	out, err := r.execute()
	if err != nil && (replay.AsSuspendSignal(err) != nil || errors.Is(err, romancy.ErrRunAborted) || errors.Is(err, storage.ErrLockNotHeld)) {
		// No outcome: stop activity attempts through the run's context so
		// they record nothing; a later run takes over.
		r.ctx.Cancel()
	}
	close(r.closedCh)
	r.wg.Wait()
	if r.closeEvent != nil {
		f.forgetSticky(r.runID)
	}
	if err != nil && replay.AsSuspendSignal(err) == nil {
		r.log.Warn("run ended", "error", err)
	}
	if replay.AsSuspendSignal(err) != nil {
		f.recheckSuspended(r.runID)
	}
	return out, err
}

// runDeadline is when a run times out: its run timeout counts from its
// start plus the backoff before its first task, and the execution timeout
// is the expiration time its chain carries. expires is true when the
// execution timeout comes first.
func runDeadline(in StartInput, a *historypb.WorkflowExecutionStartedEventAttributes) (deadline time.Time, expires bool) {
	if d := a.GetWorkflowRunTimeout().AsDuration(); d > 0 {
		deadline = in.StartTime.Add(a.GetFirstWorkflowTaskBackoff().AsDuration() + d)
	}
	if e := a.GetWorkflowExecutionExpirationTime(); e != nil && !e.AsTime().IsZero() {
		if exp := e.AsTime(); deadline.IsZero() || !deadline.Before(exp) {
			deadline, expires = exp, true
		}
	}
	return deadline, expires
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (r *run) execute() (Output, error) {
	if err := romancy.Subscribe(r.ctx, Inbox, romancy.ModeDirect); err != nil {
		return Output{}, err
	}
	r.history = []*historypb.HistoryEvent{startedEvent(r.in, r.attrs)}
	for k := 1; ; k++ {
		rec, ok, err := r.peekRound(k)
		if err != nil {
			return Output{}, err
		}
		if !ok {
			break
		}
		if err := r.replayReceives(rec.Receives); err != nil {
			return Output{}, err
		}
		events, err := decodeEvents(rec.History)
		if err != nil {
			return Output{}, err
		}
		r.apply(events)
		r.k, r.lastSticky = k, rec.Sticky
	}
	for r.wtAttempt > 1 {
		raw, ok := r.ctx.GetCachedResultRaw(wtRetryID(r.k+1, r.wtAttempt))
		if !ok {
			break
		}
		var w wtRetry
		if err := json.Unmarshal(raw, &w); err != nil {
			return Output{}, errHistory("%s: %v", wtRetryID(r.k+1, r.wtAttempt), err)
		}
		r.wtAttempt = w.Next
	}
	if r.k > 0 {
		r.log.Info("replayed recorded rounds", "rounds", r.k, "events", len(r.history),
			"pending_activities", len(r.acts), "timers", len(r.timers))
	}
	if r.closeEvent != nil {
		return r.finish()
	}
	if r.k == 0 && r.wtAttempt == 1 {
		// SignalWithStart's signal is event 2.
		if r.in.Signal != nil {
			r.carry = append(r.carry, r.inboxEvent(*r.in.Signal)...)
		}
		// A cron or retry run, and a delayed start, wait before the first
		// task. A signal ends a start delay early (SignalWithStart's own
		// does not); in a cron or retry run it waits for the task.
		if b := r.attrs.GetFirstWorkflowTaskBackoff().AsDuration(); b > 0 {
			early := r.attrs.GetInitiator() == enumspb.CONTINUE_AS_NEW_INITIATOR_UNSPECIFIED
			inputs, err := r.collect(r.in.StartTime.Add(b), early)
			r.carry = append(r.carry, inputs...)
			if err != nil {
				return r.endOn(err, nil)
			}
		}
	}
	for {
		var inputs []*historypb.HistoryEvent
		var err error
		switch {
		case r.k == 0 && r.wtAttempt == 1:
			// The first task: what is there now (signals sent before it).
			inputs, err = r.collect(time.Now(), false)
		case r.wtAttempt > 1 || r.forceTask:
			// A retry goes out at once, as on a Temporal server (attempt 2
			// right after the failure, attempt 3 right after attempt 2
			// timed out, on the CLI's dev server).
			inputs, err = r.collect(time.Now(), false)
		default:
			inputs, err = r.collect(time.Time{}, true)
		}
		r.carry = append(r.carry, inputs...)
		if err != nil {
			return r.endOn(err, nil)
		}
		if err := r.workflowTask(); err != nil {
			return r.endOn(err, nil)
		}
		if r.closeEvent != nil {
			return r.finish()
		}
	}
}

// errRunTimedOut is how waits report that the run's deadline passed.
var errRunTimedOut = errors.New("temporalcompat: the run timed out")

// endOn ends the run on a wait's error: a deadline that passed closes the
// run with WorkflowExecutionTimedOut (round holds the events of a workflow
// task in flight, if any; carry is recorded with it); other errors end the
// run without an outcome.
func (r *run) endOn(err error, round []*historypb.HistoryEvent) (Output, error) {
	if !errors.Is(err, errRunTimedOut) {
		return Output{}, err
	}
	if round == nil {
		round = r.numbered(r.carry, r.nextID)
	}
	at := time.Now()
	var state enumspb.RetryState
	var next *StartInput
	if r.expires {
		state = enumspb.RETRY_STATE_TIMEOUT
	} else {
		next, state = r.successor(closeTimedOut, nil, nil, at)
	}
	ev := newEvent(at, &historypb.WorkflowExecutionTimedOutEventAttributes{RetryState: state, NewExecutionRunId: nextRunID(next)})
	ev.EventId = r.nextID
	if len(round) > 0 {
		ev.EventId = round[len(round)-1].EventId + 1
	}
	r.log.Info("run timed out", "retry_state", state.String(), "next_run", nextRunID(next))
	if _, err := r.record(append(round, ev), "", &closeSpec{Status: statusTimedOut, Next: next}, nil); err != nil {
		return Output{}, err
	}
	return r.finish()
}

// numbered copies events and gives them IDs from id on.
func (r *run) numbered(events []*historypb.HistoryEvent, id int64) []*historypb.HistoryEvent {
	out := make([]*historypb.HistoryEvent, 0, len(events))
	for _, e := range events {
		c := proto.Clone(e).(*historypb.HistoryEvent)
		c.EventId = id
		id++
		out = append(out, c)
	}
	linkStarted(out)
	return out
}

func nextRunID(next *StartInput) string {
	if next == nil {
		return ""
	}
	return next.RunID
}

// apply appends recorded events and updates the execution state from them.
func (r *run) apply(events []*historypb.HistoryEvent) {
	for _, e := range events {
		r.history = append(r.history, e)
		r.nextID = e.GetEventId() + 1
		switch a := e.Attributes.(type) {
		case *historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes:
			r.schedAtt = max(a.WorkflowTaskScheduledEventAttributes.GetAttempt(), 1)
			r.schedSticky = a.WorkflowTaskScheduledEventAttributes.GetTaskQueue().GetKind() == enumspb.TASK_QUEUE_KIND_STICKY
		case *historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes:
			r.lastStarted = a.WorkflowTaskCompletedEventAttributes.GetStartedEventId()
			r.wtAttempt = 1
		case *historypb.HistoryEvent_WorkflowTaskFailedEventAttributes:
			if a.WorkflowTaskFailedEventAttributes.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
				// New events came while the task closed the workflow: a new
				// task with them at once, not a failed attempt.
				r.wtAttempt, r.forceTask = 1, true
				break
			}
			r.wtAttempt = r.schedAtt + 1
		case *historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes:
			if r.schedSticky {
				// A task on a sticky queue that timed out: the next one goes
				// to the normal queue as attempt 1 (the CLI's dev server, s3d).
				r.wtAttempt, r.forceTask = 1, true
				break
			}
			r.wtAttempt = r.schedAtt + 1
		case *historypb.HistoryEvent_WorkflowExecutionCancelRequestedEventAttributes:
			r.cancelRequested = true
		case *historypb.HistoryEvent_ActivityTaskScheduledEventAttributes:
			r.acts[e.EventId] = &actState{
				sched: e.EventId, attrs: a.ActivityTaskScheduledEventAttributes,
				scheduledAt: e.EventTime.AsTime(), cancelCh: make(chan struct{}),
			}
		case *historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes:
			if act := r.acts[a.ActivityTaskCancelRequestedEventAttributes.GetScheduledEventId()]; act != nil {
				act.cancelRequested, act.cancelEventID = true, e.EventId
			}
		case *historypb.HistoryEvent_ActivityTaskCompletedEventAttributes, *historypb.HistoryEvent_ActivityTaskFailedEventAttributes,
			*historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes, *historypb.HistoryEvent_ActivityTaskCanceledEventAttributes:
			delete(r.acts, activityScheduledID(e))
		case *historypb.HistoryEvent_TimerStartedEventAttributes:
			t := a.TimerStartedEventAttributes
			r.timers[t.GetTimerId()] = &timerState{id: t.GetTimerId(), startedID: e.EventId,
				deadline: e.EventTime.AsTime().Add(t.GetStartToFireTimeout().AsDuration())}
		case *historypb.HistoryEvent_TimerFiredEventAttributes:
			delete(r.timers, a.TimerFiredEventAttributes.GetTimerId())
		case *historypb.HistoryEvent_TimerCanceledEventAttributes:
			delete(r.timers, a.TimerCanceledEventAttributes.GetTimerId())
		}
		if isClose(e.EventType) {
			r.closeEvent = e
		}
	}
}

func (r *run) wtTimeout() time.Duration { return r.attrs.GetWorkflowTaskTimeout().AsDuration() }

// workflowTask hands one workflow task to the worker and records the round.
func (r *run) workflowTask() (err error) {
	now := time.Now().UTC()
	round := r.numbered(r.carry, r.nextID)
	id := r.nextID + int64(len(round))
	// The worker that ran the previous task gets this one on its sticky queue
	// with a partial history. The event names the queue that worker asked
	// for even when the task goes to the normal queue instead (a new owner
	// after a takeover, a worker that shut down): Temporal names it too and
	// hands the task to the normal queue at once when the sticky worker is
	// gone (12ms after the activity completed in s2 on the CLI's dev server).
	stickyQ, named := "", r.lastSticky
	if si, ok := r.f.stickyFor(r.runID); ok && r.lastStarted > 0 && si.lastStarted == r.lastStarted {
		stickyQ, named = si.queue, si.queue
	}
	tq := &taskqueuepb.TaskQueue{Name: r.queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
	if named != "" {
		tq = &taskqueuepb.TaskQueue{Name: named, Kind: enumspb.TASK_QUEUE_KIND_STICKY, NormalName: r.queue}
	}
	sched := newEvent(now, &historypb.WorkflowTaskScheduledEventAttributes{
		TaskQueue:           tq,
		StartToCloseTimeout: durationpb.New(r.wtTimeout()),
		Attempt:             r.wtAttempt,
	})
	sched.EventId = id
	id++
	started := newEvent(now, &historypb.WorkflowTaskStartedEventAttributes{
		ScheduledEventId: sched.EventId, RequestId: uuid.NewString(),
	})
	started.EventId = id
	id++
	round = append(round, sched, started)
	full := make([]*historypb.HistoryEvent, 0, len(r.history)+len(round))
	full = append(append(full, r.history...), round...)

	if r.wtAttempt > 1 {
		if _, err := wtRetryActivity.Execute(r.ctx, wtRetry{Next: r.wtAttempt + 1},
			romancy.WithActivityID(wtRetryID(r.k+1, r.wtAttempt))); err != nil {
			return err
		}
	}
	res, err := r.dispatch(full, started, stickyQ)
	if err != nil {
		if errors.Is(err, errRunTimedOut) {
			// The run timed out while the worker had the task: the task's
			// events stay, the timeout closes the run, and the worker's
			// response finds nothing.
			_, err = r.endOn(err, round)
		}
		return err
	}
	if res.ack != nil {
		// The worker's RPC returns once its response is handled.
		defer func() { res.ack <- err }()
	}
	r.forceTask = false
	retryLater := func() {
		r.wtAttempt++ // recorded by wtRetry before this attempt went out
	}
	failTask := func(cause enumspb.WorkflowTaskFailedCause, failure *failurepb.Failure, identity string) error {
		ev := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
			ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
			Cause: cause, Failure: failure, Identity: identity,
		})
		ev.EventId = id
		r.f.forgetSticky(r.runID)
		if r.wtAttempt == 1 || cause == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
			// The first failure is recorded; later attempts are transient,
			// as on a Temporal server (the SDK does not even report them).
			_, err := r.record(append(round, ev), "", nil, nil)
			return err
		}
		retryLater()
		return nil
	}
	switch {
	case res.completed != nil:
		c := res.completed
		done := newEvent(time.Now(), &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
			Identity: c.GetIdentity(),
			// Deprecated in the API, but the SDK sends it and the server records it.
			BinaryChecksum: c.GetBinaryChecksum(), //nolint:staticcheck
			SdkMetadata:    c.GetSdkMetadata(), MeteringMetadata: c.GetMeteringMetadata(),
		})
		done.EventId = id
		cmdEvents, closing, err := r.commandEvents(c, done.EventId, done.EventTime.AsTime(), id+1)
		if err != nil {
			r.log.Warn("workflow task completed with a command that is not supported", "error", err)
			return failTask(enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNSPECIFIED, &failurepb.Failure{Message: err.Error()}, c.GetIdentity())
		}
		unhandled := func() []*historypb.HistoryEvent {
			ev := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
				ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
				Cause:    enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND,
				Failure:  &failurepb.Failure{Message: "UnhandledCommand"},
				Identity: c.GetIdentity(),
			})
			ev.EventId = id
			return append(slices.Clone(round), ev)
		}
		var alt []*historypb.HistoryEvent
		if closing != nil {
			alt = unhandled()
			n, err := r.newInputs()
			if err != nil {
				return err
			}
			if n > 0 {
				// The server's rule: a task that closes the workflow while
				// new events wait fails, and a new task delivers them.
				r.log.Info("workflow task closed the workflow while new events waited: UNHANDLED_COMMAND", "new_inputs", n)
				r.f.forgetSticky(r.runID)
				_, err := r.record(alt, "", nil, nil)
				return err
			}
		}
		round = append(round, done)
		round = append(round, cmdEvents...)
		sticky := ""
		if !r.f.opts.NoSticky && closing == nil {
			sticky = c.GetStickyAttributes().GetWorkerTaskQueue().GetName()
		}
		closed, err := r.record(round, sticky, closing, alt)
		if err != nil {
			return err
		}
		if closing != nil && !closed {
			// A message reached the inbox before the round was recorded.
			r.f.forgetSticky(r.runID)
			return nil
		}
		if sticky != "" {
			r.f.setSticky(r.runID, sticky, started.EventId)
		}
		r.forceTask = r.forceTask || c.GetForceCreateNewWorkflowTask()
		r.effects()
	case res.failed != nil:
		r.log.Warn("workflow task failed", "attempt", r.wtAttempt, "cause", res.failed.GetCause().String(),
			"failure", res.failed.GetFailure().GetMessage())
		return failTask(res.failed.GetCause(), res.failed.GetFailure(), res.failed.GetIdentity())
	case res.timedOut:
		r.log.Warn("workflow task timed out", "attempt", r.wtAttempt)
		ev := newEvent(time.Now(), &historypb.WorkflowTaskTimedOutEventAttributes{
			ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
			TimeoutType: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
		})
		ev.EventId = id
		r.f.forgetSticky(r.runID)
		if r.wtAttempt == 1 {
			_, err := r.record(append(round, ev), "", nil, nil)
			return err
		}
		retryLater()
	}
	return nil
}

// newInputs counts the inputs that arrived while the task ran: activity
// outcomes, due timers, inbox messages. They are not taken yet.
func (r *run) newInputs() (int, error) {
	n := len(r.done)
	now := time.Now()
	for _, t := range r.timers {
		if !t.fired && !t.deadline.After(now) {
			n++
		}
	}
	if _, ok := r.ctx.GetCachedResult(receiveID(r.receives + 1)); ok {
		n++
	}
	pending, err := r.s.GetPendingChannelMessagesForInstance(r.ctx.Context(), r.runID, inboxChannel(r.runID))
	if err != nil {
		return 0, fmt.Errorf("peek inbox: %v: %w", err, romancy.ErrRunAborted)
	}
	return n + len(pending), nil
}

// dispatch puts the task on the worker's sticky queue with the events it
// has not seen when the worker of this process completed the previous
// task, and on the normal queue with the full history otherwise.
func (r *run) dispatch(full []*historypb.HistoryEvent, started *historypb.HistoryEvent, stickyQ string) (wtResult, error) {
	token := fmt.Sprintf(`{"k":"wt","wf":%q,"run":%q,"e":%d,"a":%d,"n":%q}`,
		r.wfID, r.runID, started.EventId, r.wtAttempt, uuid.NewString()[:8])
	it := &wtItem{
		token: token, runID: r.runID, started: started, full: full,
		taken: make(chan struct{}), result: make(chan wtResult), gone: make(chan struct{}),
		resp: &workflowservice.PollWorkflowTaskQueueResponse{
			TaskToken:                  []byte(token),
			WorkflowExecution:          &commonpb.WorkflowExecution{WorkflowId: r.wfID, RunId: r.runID},
			WorkflowType:               r.attrs.GetWorkflowType(),
			PreviousStartedEventId:     r.lastStarted,
			StartedEventId:             started.EventId,
			Attempt:                    r.wtAttempt,
			WorkflowExecutionTaskQueue: &taskqueuepb.TaskQueue{Name: r.queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			ScheduledTime:              started.EventTime,
		},
	}
	q, kind, events := r.queue, "full", full
	if stickyQ != "" {
		q, kind = stickyQ, "partial"
		for i, e := range full {
			if e.EventId > r.lastStarted {
				events = full[i:]
				break
			}
		}
	}
	it.resp.History = &historypb.History{Events: events}
	r.f.addWT(it)
	defer r.f.dropWT(it)
	defer close(it.gone)
	queue := r.f.wtQueue(q)
	queue.push(it)
	defer func() { queue.remove(it) }()
	r.log.Info("workflow task", "k", r.k+1, "attempt", r.wtAttempt, "history", kind, "events", len(events),
		"first", events[0].EventId, "previous_started", r.lastStarted, "started", started.EventId, "queue", q)

	var stickyC, timeoutC, deadlineC <-chan time.Time
	if kind == "partial" {
		t := time.NewTimer(stickyScheduleToStart)
		defer t.Stop()
		stickyC = t.C
	}
	if !r.deadline.IsZero() {
		t := time.NewTimer(time.Until(r.deadline))
		defer t.Stop()
		deadlineC = t.C
	}
	taken := it.taken
	tick := time.NewTicker(r.f.opts.PollInterval)
	defer tick.Stop()
	var timeoutTimer *time.Timer
	defer func() {
		if timeoutTimer != nil {
			timeoutTimer.Stop()
		}
	}()
	for {
		select {
		case <-taken:
			taken, stickyC = nil, nil
			timeoutTimer = time.NewTimer(r.wtTimeout())
			timeoutC = timeoutTimer.C
		case res := <-it.result:
			return res, nil
		case <-timeoutC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				// A response claimed the task just now: take it.
				timeoutC = nil
				continue
			}
			return wtResult{timedOut: true}, nil // a late response finds nothing
		case <-deadlineC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				deadlineC = nil // a response claimed the task just now: take it
				continue
			}
			return wtResult{}, errRunTimedOut
		case <-stickyC:
			// Nobody polls the sticky queue: its worker is gone. The task
			// goes to the normal queue with the full history.
			if queue.remove(it) {
				r.f.forgetSticky(r.runID)
				it.resp.History = &historypb.History{Events: full}
				queue = r.f.wtQueue(r.queue)
				queue.push(it)
				r.log.Info("sticky queue not polled: full history to the normal queue", "queue", q)
			}
		case <-tick.C:
			if err := r.checkRunning(); err != nil {
				return wtResult{}, err
			}
		case <-r.ctx.Done():
			return wtResult{}, fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
		}
	}
}

// commandEvents turns the worker's commands into events with IDs from
// nextID on. closing is set when a command closes the run.
func (r *run) commandEvents(c *workflowservice.RespondWorkflowTaskCompletedRequest, completedID int64, now time.Time, nextID int64) (_ []*historypb.HistoryEvent, closing *closeSpec, _ error) {
	var out []*historypb.HistoryEvent
	add := func(attrs proto.Message) *historypb.HistoryEvent {
		e := newEvent(now, attrs)
		e.EventId = nextID
		nextID++
		out = append(out, e)
		return e
	}
	type cancelCheck struct {
		a     *actState
		reqID int64
	}
	var cancels []cancelCheck
	for _, cmd := range c.GetCommands() {
		if closing != nil {
			break // nothing follows a close event
		}
		switch cmd.GetCommandType() {
		case enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK:
			a := cmd.GetScheduleActivityTaskCommandAttributes()
			tq := a.GetTaskQueue()
			if tq.GetName() == "" {
				tq = &taskqueuepb.TaskQueue{Name: r.queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
			}
			startToClose := a.GetStartToCloseTimeout()
			if startToClose.AsDuration() <= 0 {
				startToClose = a.GetScheduleToCloseTimeout()
			}
			if startToClose.AsDuration() <= 0 {
				return nil, nil, fmt.Errorf("activity %s has neither StartToClose nor ScheduleToClose timeout", a.GetActivityType().GetName())
			}
			add(&historypb.ActivityTaskScheduledEventAttributes{
				ActivityId: a.GetActivityId(), ActivityType: a.GetActivityType(), TaskQueue: tq,
				Header: a.GetHeader(), Input: a.GetInput(),
				ScheduleToCloseTimeout: a.GetScheduleToCloseTimeout(), ScheduleToStartTimeout: a.GetScheduleToStartTimeout(),
				StartToCloseTimeout: startToClose, HeartbeatTimeout: a.GetHeartbeatTimeout(),
				WorkflowTaskCompletedEventId: completedID, RetryPolicy: withRetryDefaults(a.GetRetryPolicy()),
				Priority: a.GetPriority(),
			})
		case enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK:
			sched := cmd.GetRequestCancelActivityTaskCommandAttributes().GetScheduledEventId()
			e := add(&historypb.ActivityTaskCancelRequestedEventAttributes{ScheduledEventId: sched, WorkflowTaskCompletedEventId: completedID})
			if a := r.acts[sched]; a != nil && !a.delivered {
				cancels = append(cancels, cancelCheck{a: a, reqID: e.EventId})
			}
		case enumspb.COMMAND_TYPE_START_TIMER:
			a := cmd.GetStartTimerCommandAttributes()
			add(&historypb.TimerStartedEventAttributes{
				TimerId: a.GetTimerId(), StartToFireTimeout: a.GetStartToFireTimeout(), WorkflowTaskCompletedEventId: completedID,
			})
		case enumspb.COMMAND_TYPE_CANCEL_TIMER:
			a := cmd.GetCancelTimerCommandAttributes()
			var startedID int64
			if t := r.timers[a.GetTimerId()]; t != nil {
				startedID = t.startedID
			}
			add(&historypb.TimerCanceledEventAttributes{
				TimerId: a.GetTimerId(), StartedEventId: startedID, WorkflowTaskCompletedEventId: completedID, Identity: c.GetIdentity(),
			})
		case enumspb.COMMAND_TYPE_RECORD_MARKER:
			a := cmd.GetRecordMarkerCommandAttributes()
			add(&historypb.MarkerRecordedEventAttributes{
				MarkerName: a.GetMarkerName(), Details: a.GetDetails(), WorkflowTaskCompletedEventId: completedID,
				Header: a.GetHeader(), Failure: a.GetFailure(),
			})
		case enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES:
			add(&historypb.UpsertWorkflowSearchAttributesEventAttributes{
				WorkflowTaskCompletedEventId: completedID,
				SearchAttributes:             cmd.GetUpsertWorkflowSearchAttributesCommandAttributes().GetSearchAttributes(),
			})
		case enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES:
			add(&historypb.WorkflowPropertiesModifiedEventAttributes{
				WorkflowTaskCompletedEventId: completedID,
				UpsertedMemo:                 cmd.GetModifyWorkflowPropertiesCommandAttributes().GetUpsertedMemo(),
			})
		case enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION:
			result := cmd.GetCompleteWorkflowExecutionCommandAttributes().GetResult()
			next, _ := r.successor(closeCompleted, nil, result, now)
			add(&historypb.WorkflowExecutionCompletedEventAttributes{
				Result: result, WorkflowTaskCompletedEventId: completedID, NewExecutionRunId: nextRunID(next),
			})
			closing = &closeSpec{Status: statusCompleted, Next: next}
		case enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION:
			failure := cmd.GetFailWorkflowExecutionCommandAttributes().GetFailure()
			next, state := r.successor(closeFailed, failure, nil, now)
			add(&historypb.WorkflowExecutionFailedEventAttributes{
				Failure: failure, RetryState: state, WorkflowTaskCompletedEventId: completedID, NewExecutionRunId: nextRunID(next),
			})
			closing = &closeSpec{Status: statusFailed, Next: next}
		case enumspb.COMMAND_TYPE_CANCEL_WORKFLOW_EXECUTION:
			add(&historypb.WorkflowExecutionCanceledEventAttributes{
				WorkflowTaskCompletedEventId: completedID, Details: cmd.GetCancelWorkflowExecutionCommandAttributes().GetDetails(),
			})
			closing = &closeSpec{Status: statusCanceled}
		case enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION:
			a := cmd.GetContinueAsNewWorkflowExecutionCommandAttributes()
			next, attrs := r.continueAsNew(a, now)
			add(&historypb.WorkflowExecutionContinuedAsNewEventAttributes{
				NewExecutionRunId: next.RunID, WorkflowType: attrs.GetWorkflowType(), TaskQueue: attrs.GetTaskQueue(),
				Input: attrs.GetInput(), WorkflowRunTimeout: attrs.GetWorkflowRunTimeout(), WorkflowTaskTimeout: attrs.GetWorkflowTaskTimeout(),
				WorkflowTaskCompletedEventId: completedID, BackoffStartInterval: a.GetBackoffStartInterval(),
				Initiator: attrs.GetInitiator(), LastCompletionResult: a.GetLastCompletionResult(),
				Header: attrs.GetHeader(), Memo: a.GetMemo(), SearchAttributes: a.GetSearchAttributes(),
			})
			closing = &closeSpec{Status: statusContinuedAsNew, Next: next}
		default:
			return nil, nil, fmt.Errorf("command %s is not supported", cmd.GetCommandType())
		}
	}
	// An activity whose attempt no worker has yet is canceled in the same
	// batch, as the server does; a started one hears of it on a heartbeat.
	// This takes the attempt off the queue before the round is recorded: if
	// recording fails the run ends, and the next run starts the activity
	// again.
	if closing == nil {
		for _, cc := range cancels {
			if cc.a.cancelIfNotStarted() {
				add(&historypb.ActivityTaskCanceledEventAttributes{
					Details: notStartedDetails, LatestCancelRequestedEventId: cc.reqID,
					ScheduledEventId: cc.a.sched, Identity: c.GetIdentity(),
				})
			}
		}
	}
	return out, closing, nil
}

// record writes round k+1 and applies it. A round that closes the run
// passes how (cl) and the round recorded instead if a message waits in the
// inbox (unhandled); closed reports which one was recorded.
func (r *run) record(events []*historypb.HistoryEvent, sticky string, cl *closeSpec, unhandled []*historypb.HistoryEvent) (closed bool, err error) {
	k := r.k + 1
	in := roundInput{
		Round:     Round{K: k, Receives: r.sinceRound, History: pj(&historypb.History{Events: events}), Sticky: sticky, Inbox: r.inboxSeq},
		Namespace: r.ns, WorkflowID: r.wfID, RunID: r.runID,
	}
	if cl != nil {
		last := events[len(events)-1]
		cl.At, cl.HistoryLength = last.GetEventTime().AsTime(), last.GetEventId()
		in.Close = cl
		if unhandled != nil {
			in.Unhandled = &Round{K: k, Receives: r.sinceRound, History: pj(&historypb.History{Events: unhandled}), Unhandled: true, Inbox: r.inboxSeq}
		}
	}
	if in.Unhandled != nil && r.f.beforeCloseRound != nil {
		r.f.beforeCloseRound(r.wfID)
	}
	got, err := roundActivity.Execute(r.ctx, in, romancy.WithActivityID(roundID(k)))
	if err != nil {
		return false, err
	}
	closed = cl != nil
	if got.Unhandled {
		r.log.Info("a message reached the inbox while the task closed the workflow: UNHANDLED_COMMAND")
		events, sticky, closed = unhandled, "", false
	}
	r.k, r.sinceRound, r.carry, r.lastSticky = k, 0, nil, sticky
	r.apply(events)
	r.log.Info("round recorded", "k", k, "events", describeAll(events))
	return closed, nil
}

// effects starts the attempts of new activities and passes cancel requests
// on to the attempts that run.
func (r *run) effects() {
	scheds := make([]int64, 0, len(r.acts))
	for s := range r.acts {
		scheds = append(scheds, s)
	}
	sort.Slice(scheds, func(i, j int) bool { return scheds[i] < scheds[j] })
	for _, s := range scheds {
		a := r.acts[s]
		if a.cancelRequested {
			a.signalCancel()
		}
		if !a.running && !a.delivered {
			r.startActivity(a)
		}
	}
}

func (r *run) checkRunning() error {
	inst, err := r.s.GetInstance(r.ctx.Context(), r.runID)
	if err != nil {
		return fmt.Errorf("read status: %v: %w", err, romancy.ErrRunAborted)
	}
	if inst != nil && isTerminal(inst.Status) {
		r.log.Warn("instance is no longer running: stopping the run", "status", inst.Status)
		return fmt.Errorf("execution ended (status %s): %w", inst.Status, romancy.ErrRunAborted)
	}
	return nil
}

func isTerminal(s storage.WorkflowStatus) bool {
	return s == storage.StatusCompleted || s == storage.StatusFailed || s == storage.StatusCancelled
}

// finish ends the romancy instance of a closed run. The Temporal status is
// the close event's; romancy's is completed, failed or cancelled.
func (r *run) finish() (Output, error) {
	e := r.closeEvent
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes:
		r.log.Info("run completed", "next_run", shortID(a.WorkflowExecutionCompletedEventAttributes.GetNewExecutionRunId()))
		return Output{Status: statusCompleted, Result: pj(a.WorkflowExecutionCompletedEventAttributes.GetResult())}, nil
	case *historypb.HistoryEvent_WorkflowExecutionContinuedAsNewEventAttributes:
		r.log.Info("run continued as new", "next_run", shortID(a.WorkflowExecutionContinuedAsNewEventAttributes.GetNewExecutionRunId()))
		return Output{Status: statusContinuedAsNew}, nil
	case *historypb.HistoryEvent_WorkflowExecutionCanceledEventAttributes:
		// A romancy workflow can only complete or fail: the instance is
		// marked cancelled directly, and the engine's completion is then
		// refused (ErrInstanceTerminated).
		if err := r.s.CancelInstance(r.ctx.Context(), r.runID, "temporal: canceled"); err != nil && !errors.Is(err, storage.ErrWorkflowNotCancellable) {
			return Output{}, fmt.Errorf("mark cancelled: %v: %w", err, romancy.ErrRunAborted)
		}
		r.log.Info("run canceled: instance marked cancelled")
		return Output{Status: statusCanceled}, nil
	case *historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes:
		r.log.Info("run failed", "next_run", shortID(a.WorkflowExecutionFailedEventAttributes.GetNewExecutionRunId()))
		return Output{}, fmt.Errorf("temporal workflow failed: %s", a.WorkflowExecutionFailedEventAttributes.GetFailure().GetMessage())
	case *historypb.HistoryEvent_WorkflowExecutionTimedOutEventAttributes:
		r.log.Info("run timed out", "next_run", shortID(a.WorkflowExecutionTimedOutEventAttributes.GetNewExecutionRunId()))
		return Output{}, errors.New("temporal workflow timed out")
	}
	return Output{}, fmt.Errorf("close event %s is not supported", e.EventType)
}

// --- waiting -----------------------------------------------------------------

func (r *run) peekRound(k int) (Round, bool, error) {
	raw, ok := r.ctx.GetCachedResultRaw(roundID(k))
	if !ok {
		return Round{}, false, nil
	}
	var rec Round
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Round{}, false, errHistory("%s: %v", roundID(k), err)
	}
	return rec, true, nil
}

// replayReceives repeats the Receive calls of a recorded round so that
// romancy's generated receive IDs stay in step.
func (r *run) replayReceives(n int) error {
	for i := 0; i < n; i++ {
		if _, ok := r.ctx.GetCachedResult(receiveID(r.receives + 1)); !ok {
			return errHistory("%s is not recorded", receiveID(r.receives+1))
		}
		if _, _, err := r.receive(); err != nil {
			return err
		}
	}
	r.sinceRound = 0
	return nil
}

// receive calls Receive on the inbox once. A timeout is not an error.
func (r *run) receive(opts ...romancy.ReceiveOption) (*InboxMessage, bool, error) {
	r.receives++
	r.sinceRound++
	msg, err := romancy.Receive[InboxMessage](r.ctx, Inbox, opts...)
	if err != nil {
		var te *romancy.ChannelMessageTimeoutError
		if errors.As(err, &te) {
			return nil, true, nil
		}
		return nil, false, err
	}
	r.inboxSeq = max(r.inboxSeq, msg.ID)
	m := msg.Data
	return &m, false, nil
}

// collect gathers the inputs of the next round. With needInput it returns
// once there is at least one; with until it returns at that time. While
// activities run it waits in the process; otherwise it calls Receive on the
// inbox with the earliest deadline as the timeout, and the run suspends
// until a message or the timeout.
func (r *run) collect(until time.Time, needInput bool) ([]*historypb.HistoryEvent, error) {
	r.effects()
	var inputs []*historypb.HistoryEvent
	for {
		// A Receive that completed while the run was suspended, or before
		// the process stopped, comes first: it arrived before anything
		// seen now.
		if _, ok := r.ctx.GetCachedResult(receiveID(r.receives + 1)); ok {
			msg, timedOut, err := r.receive()
			if err != nil {
				return nil, err
			}
			if !timedOut {
				inputs = append(inputs, r.inboxEvent(*msg)...)
			}
			continue
		}
		// What is there now.
		for more := true; more; {
			select {
			case d := <-r.done:
				in, err := r.onDone(d)
				if err != nil {
					return nil, err
				}
				inputs = append(inputs, in...)
			default:
				more = false
			}
		}
		inputs = append(inputs, r.dueTimers()...)
		in, err := r.drainInbox()
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, in...)
		if !r.deadline.IsZero() && !time.Now().Before(r.deadline) {
			return inputs, errRunTimedOut
		}
		if needInput && len(inputs) > 0 {
			return inputs, nil
		}
		if !until.IsZero() && !time.Now().Before(until) {
			return inputs, nil
		}
		// Wait: in the process while activities run or a deadline is near,
		// else suspended on the inbox.
		deadline, has := r.nextDeadline()
		if !until.IsZero() && (!has || until.Before(deadline)) {
			deadline, has = until, true
		}
		idle := len(inputs) == 0 && len(r.carry) == 0 && needInput
		if len(r.live) > 0 || (has && time.Until(deadline) <= r.f.opts.WaitInProcess) {
			r.local.idle.Store(idle)
			d, err := r.waitInProcess(until)
			r.local.idle.Store(false)
			if err != nil {
				return nil, err
			}
			if d != nil {
				in, err := r.onDone(*d)
				if err != nil {
					return nil, err
				}
				inputs = append(inputs, in...)
			}
			continue
		}
		var opts []romancy.ReceiveOption
		if has {
			// romancy notices an expired wait on its own schedule (every
			// few seconds): the run comes back ahead of the deadline and
			// waits out the rest in the process, so timers fire on time.
			opts = append(opts, romancy.WithReceiveTimeout(time.Until(deadline)-r.f.opts.WaitInProcess/2))
		}
		r.log.Info("wait: Receive on the inbox (the run suspends)", "timeout", time.Until(deadline).Round(time.Millisecond).String(),
			"has_timeout", has, "receive_id", receiveID(r.receives+1))
		r.local.idle.Store(idle)
		msg, timedOut, err := r.receive(opts...)
		r.local.idle.Store(false)
		if err != nil {
			return nil, err
		}
		if !timedOut {
			inputs = append(inputs, r.inboxEvent(*msg)...)
		}
	}
}

// waitInProcess waits, with activities running, for an outcome, a timer, the
// end of until, or the next poll of the inbox and the status.
func (r *run) waitInProcess(until time.Time) (*actDone, error) {
	var timerC <-chan time.Time
	deadline, has := r.nextDeadline()
	if !until.IsZero() && (!has || until.Before(deadline)) {
		deadline, has = until, true
	}
	if has {
		t := time.NewTimer(time.Until(deadline))
		defer t.Stop()
		timerC = t.C
	}
	tick := time.NewTicker(r.f.opts.PollInterval)
	defer tick.Stop()
	select {
	case d := <-r.done:
		return &d, nil
	case <-timerC:
	case <-r.local.wake:
	case <-tick.C:
		return nil, r.checkRunning()
	case <-r.ctx.Done():
		return nil, fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
	}
	return nil, nil
}

// drainInbox receives the inbox messages already there; Receive finds them
// pending and does not suspend.
func (r *run) drainInbox() ([]*historypb.HistoryEvent, error) {
	pending, err := r.s.GetPendingChannelMessagesForInstance(r.ctx.Context(), r.runID, inboxChannel(r.runID))
	if err != nil {
		return nil, fmt.Errorf("peek inbox: %v: %w", err, romancy.ErrRunAborted)
	}
	var inputs []*historypb.HistoryEvent
	for range pending {
		msg, timedOut, err := r.receive()
		if err != nil {
			return nil, err
		}
		if !timedOut {
			inputs = append(inputs, r.inboxEvent(*msg)...)
		}
	}
	return inputs, nil
}

// inboxEvent is the event of an inbox message; a second cancel request has
// none.
func (r *run) inboxEvent(m InboxMessage) []*historypb.HistoryEvent {
	if m.Kind == "cancel" {
		if r.cancelRequested {
			return nil
		}
		r.cancelRequested = true
		return []*historypb.HistoryEvent{newEvent(time.Now(), &historypb.WorkflowExecutionCancelRequestedEventAttributes{Cause: m.Reason, Identity: m.Identity})}
	}
	header := &commonpb.Header{}
	if len(m.Header) == 0 || decodeInto(m.Header, header) != nil {
		header = nil
	}
	return []*historypb.HistoryEvent{newEvent(time.Now(), &historypb.WorkflowExecutionSignaledEventAttributes{
		SignalName: m.Name, Input: payloads(m.Input), Identity: m.Identity, Header: header,
	})}
}

// nextDeadline is the earliest of the timers and the run's deadline.
func (r *run) nextDeadline() (time.Time, bool) {
	first, found := r.deadline, !r.deadline.IsZero()
	for _, t := range r.timers {
		if t.fired {
			continue
		}
		if !found || t.deadline.Before(first) {
			first, found = t.deadline, true
		}
	}
	return first, found
}

func (r *run) dueTimers() []*historypb.HistoryEvent {
	now := time.Now()
	var due []*timerState
	for _, t := range r.timers {
		if !t.fired && !t.deadline.After(now) {
			due = append(due, t)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].startedID < due[j].startedID })
	out := make([]*historypb.HistoryEvent, 0, len(due))
	for _, t := range due {
		t.fired = true
		out = append(out, newEvent(now, &historypb.TimerFiredEventAttributes{TimerId: t.id, StartedEventId: t.startedID}))
	}
	return out
}

// onDone takes the outcome of an activity's goroutine.
func (r *run) onDone(d actDone) ([]*historypb.HistoryEvent, error) {
	d.a.running = false
	delete(r.live, d.a)
	if d.err != nil {
		return nil, d.err
	}
	if r.acts[d.a.sched] != d.a || d.fin.kind == "" {
		return nil, nil // closed already (canceled before it started) or abandoned
	}
	d.a.delivered = true
	return r.activityEvents(d.a, d.fin), nil
}
