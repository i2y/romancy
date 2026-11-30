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
	protocolpb "go.temporal.io/api/protocol/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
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
	// UserMetadata is the start request's (protojson sdk UserMetadata):
	// event 1 carries it, as on a Temporal server.
	UserMetadata json.RawMessage `json:"user_metadata,omitempty"`
	// RequestID is the start request's ID (Describe's RequestIdInfos).
	RequestID string `json:"request_id,omitempty"`
	// Links are the start request's links (linksJSON): event 1 carries
	// them, as on a Temporal server.
	Links json.RawMessage `json:"links,omitempty"`
	// TaskID is event 1's TaskId (nextTaskID), given when the run is
	// created.
	TaskID int64 `json:"task_id,omitempty"`
	// Reset is set on a run that ResetWorkflowExecution created; StartTime
	// is then the reset's time.
	Reset *ResetStart `json:"reset,omitempty"`
}

// ResetStart is how a run that ResetWorkflowExecution created begins
// (reset.go): with the events of the base run up to the reset point, then
// the events the reset wrote after them, as a Temporal server's reset run
// begins on a fork of the base run's history.
type ResetStart struct {
	BaseRunID string `json:"base_run_id"`
	History   []byte `json:"history"` // proto binary History, from event 1
	// Point is the last event of the base run that History begins with: a
	// Temporal server's LowestCommonAncestorEventId. A child initiated up
	// to it may run already, started by the base run (startChild).
	Point int64 `json:"point,omitempty"`
}

// firstEvents are the events a run begins with: event 1, made from its
// input, or for a reset run the history the reset gave it.
func firstEvents(in StartInput, attrs *historypb.WorkflowExecutionStartedEventAttributes) ([]*historypb.HistoryEvent, error) {
	if in.Reset == nil {
		return []*historypb.HistoryEvent{startedEvent(in, attrs)}, nil
	}
	return decodeEvents(in.Reset.History)
}

// Output is the romancy output of a Temporal run.
type Output struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"` // protojson Payloads
}

// Round is the record of one workflow task (round:<k>).
type Round struct {
	K        int    `json:"k"`
	Receives int    `json:"receives"` // Receive calls on the inbox since the previous round
	History  []byte `json:"history"`  // proto binary History: the events the round added
	// HistorySize and HistoryCount are the run's history size and length
	// after this round: the sum eventBytes counts, and the last event ID.
	HistorySize  int64 `json:"history_size,omitempty"`
	HistoryCount int64 `json:"history_count,omitempty"`
	// Unhandled marks the round recorded instead of a closing one because
	// a message reached the inbox first (roundInput.Unhandled).
	Unhandled bool `json:"unhandled,omitempty"`
	// Sticky is the sticky queue the worker that completed the task asked
	// for (empty when the task failed or timed out). The next
	// WorkflowTaskScheduled names it even when this process cannot reach the
	// queue, as on a Temporal server.
	Sticky string `json:"sticky,omitempty"`
	// StickyTimeout is the schedule-to-start timeout the worker asked for
	// with Sticky: a task on the sticky queue that no worker starts in it
	// times out (TaskQueueScheduleToStartTimeout).
	StickyTimeout time.Duration `json:"sticky_timeout,omitempty"`
	// Unstuck: the task named a sticky queue and a worker took it from
	// another queue, which made the run not sticky any more, as on a
	// Temporal server (RecordWorkflowTaskStarted).
	Unstuck bool `json:"unstuck,omitempty"`
	// Inbox is the ID of the last inbox message the run had taken.
	Inbox int64 `json:"inbox,omitempty"`
	// Rejected are the updates the task rejected: a rejection has no
	// event. A round with no events is a speculative task the worker
	// answered with rejections only.
	Rejected []string `json:"rejected,omitempty"`
	// Attempt is the next workflow task's attempt when the round's events
	// do not make it: the inputs a transient task's force close wrote
	// (forceCloseBuffered).
	Attempt int32 `json:"attempt,omitempty"`
	// Quiet marks a round of options updates alone, which the run took
	// while it had no workflow task (run.recordQuiet).
	Quiet bool `json:"quiet,omitempty"`
	// Buffered is, for a round that is not quiet, the inbox message ID of
	// the last options update sent to the run when the round was recorded
	// (wfRecord.Options): an options update up to it came while a worker
	// had the round's task, which a Temporal server buffers, and the next
	// task delivers it; a later one came while the run had none
	// (run.quiet).
	Buffered int64 `json:"buffered,omitempty"`
}

// InboxMessage is what the per-execution inbox (a direct channel) carries.
type InboxMessage struct {
	Kind     string          `json:"kind"` // signal | cancel | child | terminated | update | options
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Header   json.RawMessage `json:"header,omitempty"`
	Identity string          `json:"identity,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	// Links are the request's links (linksJSON), which the signaled or
	// cancel requested event carries, as on a Temporal server.
	Links json.RawMessage `json:"links,omitempty"`
	// External is the execution a signal or a cancel request came from
	// (another workflow's command, or its parent close policy), and
	// ExternalInitiated the RequestCancelExternal event that sent a cancel.
	External          *execRef `json:"external,omitempty"`
	ExternalInitiated int64    `json:"external_initiated,omitempty"`
	// A child's close (Kind child): the parent's initiated event, the
	// child's run that closed, and its close event. An options update
	// (Kind options): its WorkflowExecutionOptionsUpdated event.
	Initiated int64           `json:"initiated,omitempty"`
	Child     *execRef        `json:"child,omitempty"`
	Event     json.RawMessage `json:"event,omitempty"`
	// An update's request (Kind update), protojson updatepb.Request.
	Update json.RawMessage `json:"update,omitempty"`
	// SkipDelay: SignalWithStart's signal to a running run. A run that
	// waits out its first task's backoff starts the task at once, as on a
	// Temporal server ("Skipped workflow start delay for signalWithStart").
	SkipDelay bool `json:"skip_delay,omitempty"`

	seq int64 // the inbox message's ID, set when the run receives it (not stored)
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
	// Updates are the update records the round changes, and
	// UnhandledUpdates those the Unhandled round changes when it is
	// recorded instead.
	Updates          []updChange `json:"updates,omitempty"`
	UnhandledUpdates []updChange `json:"unhandled_updates,omitempty"`
}

// closeSpec is how a round closes its run.
type closeSpec struct {
	Status        string      `json:"status"`
	At            time.Time   `json:"at"`
	HistoryLength int64       `json:"history_length"`
	Next          *StartInput `json:"next,omitempty"` // continue-as-new, a retry, the next cron run
	// Parent is told of the close (a close with no successor of a child).
	Parent *parentNote `json:"parent,omitempty"`
}

// recordRound is the body of the round activity (Frontend.roundAct). It
// takes the workflow ID's record lock in the transaction that records the
// round (registry.go): a terminate or a newer run stops it, and a closing
// round sees every signal accepted before it. A write conflict runs the body
// again (romancy restarts SQLite write conflicts; the retry policy covers
// the rest); every other error aborts the run, so a failure is never
// recorded in place of a round.
func (f *Frontend) recordRound(ctx context.Context, in roundInput) (Round, error) {
	abort := func(err error) error { return abortOn(fmt.Sprintf("record round %d", in.Round.K), err) }
	st := f.app.Storage()
	afterCommit(ctx, st, func(context.Context) { f.hist.notify() }) // the round is in the history then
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
		// As the server's hasBufferedEventsOrMessages, which counts the
		// buffered events only: an update the run has not taken does not
		// keep the workflow from closing (the close aborts it).
		if slices.ContainsFunc(pending, func(m *storage.ChannelMessage) bool { return !isUpdateMessage(m.Data) }) {
			if err := writeUpdates(ctx, st, in.Namespace, in.RunID, in.UnhandledUpdates); err != nil {
				return Round{}, abort(err)
			}
			unhandled := *in.Unhandled
			unhandled.Buffered = rec.Options
			rec.Stats = &runHistoryStats{RunID: in.RunID, Size: unhandled.HistorySize, Count: unhandled.HistoryCount}
			if unhandled.Inbox > rec.Inbox {
				rec.Inbox = unhandled.Inbox
			}
			if err := writeRecord(ctx, st, path, rec, version); err != nil {
				return Round{}, abort(err)
			}
			return unhandled, nil
		}
	}
	if !in.Round.Quiet {
		in.Round.Buffered = rec.Options
	}
	events, err := decodeEvents(in.Round.History)
	if err != nil {
		return Round{}, abort(err)
	}
	if err := upsertRunAttributes(ctx, st, in.Namespace, in.RunID, events); err != nil {
		return Round{}, abort(err)
	}
	if err := writeUpdates(ctx, st, in.Namespace, in.RunID, in.Updates); err != nil {
		return Round{}, abort(err)
	}
	for _, e := range events {
		if e.GetEventType() == enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED && !rec.Children {
			// A terminate leaves the parent close policy to the run's instance.
			rec.Children = true
		}
	}
	rec.Stats = &runHistoryStats{RunID: in.RunID, Size: in.Round.HistorySize, Count: in.Round.HistoryCount}
	if in.Round.Inbox > rec.Inbox {
		rec.Inbox = in.Round.Inbox
	}
	if c := in.Close; c != nil {
		if err := closeRun(ctx, st, in.Namespace, in.RunID, c.Status, c.At, c.HistoryLength, nextRunID(c.Next)); err != nil {
			return Round{}, abort(err)
		}
		if c.Next == nil && len(events) > 0 {
			child := execRef{WorkflowID: in.WorkflowID, RunID: in.RunID, FirstRunID: rec.FirstRunID}
			if err := f.notifyParent(ctx, in.Namespace, c.Parent, child, events[len(events)-1]); err != nil {
				return Round{}, abort(err)
			}
		}
		if c.Next != nil {
			attrs := &historypb.WorkflowExecutionStartedEventAttributes{}
			if err := decodeInto(c.Next.Attrs, attrs); err != nil {
				return Round{}, abort(err)
			}
			if err := createRun(ctx, st, newRun{in: *c.Next, attrs: attrs}); err != nil {
				return Round{}, abort(err)
			}
			rec.RunID, rec.Open, rec.Status, rec.RequestID, rec.Inbox, rec.Children, rec.Signals = c.Next.RunID, true, statusRunning, c.Next.RequestID, 0, false, 0
			rec.Attached, rec.Options = nil, 0
			rec.Stats = nil
		} else {
			rec.Open, rec.Status = false, c.Status
			if err := f.notifySchedule(ctx, rec); err != nil {
				return Round{}, abort(err)
			}
		}
	}
	if err := writeRecord(ctx, st, path, rec, version); err != nil {
		return Round{}, abort(err)
	}
	return in.Round, nil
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
	histBytes   int64                     // their size, as a Temporal server counts it
	nextID      int64
	lastStarted int64 // started event ID of the last completed workflow task
	k           int   // rounds recorded
	receives    int   // Receive calls on the inbox in this run
	inboxSeq    int64 // ID of the last inbox message taken
	// pokesSeen and outcomesSeen are the pokes and the counted activity
	// outcomes the driver has taken in (localRun, awaitSettled).
	pokesSeen, outcomesSeen int64
	// held are inputs taken that wait for the next look at the inputs,
	// which takes them first: those a terminate that did not happen took
	// while it held the driver (hold), and the activity outcomes and timers
	// that came while a worker has the workflow task (bufferFull).
	held []*historypb.HistoryEvent
	// roundAttempt is the next round's Round.Attempt (record), and
	// quietRound its Round.Quiet.
	roundAttempt int32
	quietRound   bool
	sinceRound   int  // of which after the last recorded round
	skipDelay    bool // SignalWithStart's signal came (InboxMessage.SkipDelay)
	inBackoff    bool // waiting for the first task's backoff, which skipDelay ends
	// stickyTimeout is the sticky schedule-to-start timeout of the
	// completion being recorded (record), lastStickyTimeout that of
	// lastSticky.
	stickyTimeout, lastStickyTimeout time.Duration

	carry []*historypb.HistoryEvent // inputs taken but not recorded yet (no IDs)
	// bufferedUpTo is the last recorded round's Buffered, and quiet are
	// the events of the options updates after it that the run took: they
	// came while the run had no workflow task, and need none (needsTask).
	bufferedUpTo int64
	quiet        map[*historypb.HistoryEvent]bool
	// changes numbers the inputs the driver made by itself (madeHere), one
	// number a change, which a Temporal server checks against the history
	// limits as it makes them (checkMade). idleChecks is set while the run
	// waits with no workflow task for an input that schedules one
	// (collect), and afterRound until the first look at the inputs after a
	// round: what came while its task ran, which the round's change flushed
	// (completionOverLimit checked it).
	changes         map[*historypb.HistoryEvent]int
	lastChange      int
	idleChecks      bool
	afterRound      bool
	wtAttempt       int32
	schedAtt        int32  // attempt of the last WorkflowTaskScheduled
	schedSticky     bool   // whether that task ran on the sticky queue it named: the server's IsStickyTaskQueueSet
	lastSticky      string // the sticky queue the last recorded round asked for
	taskUnstuck     bool   // the task in flight named a sticky queue and a worker took it from another (Round.Unstuck)
	forceTask       bool
	heartbeat       bool                   // the last completion asked for a new task (ForceCreateNewWorkflowTask)
	origScheduled   *timestamppb.Timestamp // the server's OriginalScheduledTime of the task in flight
	closeAttempted  bool                   // the server's IsWorkflowCloseAttempted (localRun)
	cancelRequested bool
	acts            map[int64]*actState
	live            map[*actState]struct{} // goroutines whose outcome the run has not taken
	timers          map[string]*timerState
	children        map[int64]*childState    // by initiated event ID
	externals       map[int64]*externalState // signals and cancel requests sent, by initiated event ID
	// resetClose: a reset terminated the run, and the run it made takes
	// over the children (closeSteps applies no parent close policy). Set
	// by terminated.
	resetClose bool
	// lateTransfers: the last round's commands that reach other executions
	// wait for the task that the round's change scheduled (collect), and
	// heldTransfers for that task to start, when it started in the change
	// (inline): a Temporal server's transfer queue carries them out after
	// the change (workflowTask, dispatch).
	lateTransfers, heldTransfers bool
	updates                      map[string]*updState // updates taken and not completed, by update ID
	admitted                     []string             // of which neither accepted nor rejected, in the order taken
	// completedUpdates are the updates the run completed (an
	// UpdateCompleted event), which a Temporal server still finds.
	completedUpdates map[string]bool
	closeEvent       *historypb.HistoryEvent
	// inline is a completion whose RPC waits to return the next workflow
	// task (ReturnNewWorkflowTask).
	inline *inlineTask

	done     chan actDone
	closedCh chan struct{}
	wg       sync.WaitGroup
}

func (f *Frontend) run(ctx *romancy.WorkflowContext, in StartInput) (Output, error) {
	// A run waits in its process while a workflow task or an activity is
	// out, which can take long (a task queue no worker polls, an hour-long
	// activity): the romancy loop that resumed it must not wait for it, nor
	// count it against its limit, or it holds back every other run.
	ctx.Detach()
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
		children:  map[int64]*childState{},
		externals: map[int64]*externalState{},
		updates:   map[string]*updState{},
		quiet:     map[*historypb.HistoryEvent]bool{},
		changes:   map[*historypb.HistoryEvent]int{},
		done:      make(chan actDone, 64),
		closedCh:  make(chan struct{}),

		completedUpdates: map[string]bool{},
	}
	r.deadline, r.expires = runDeadline(in, attrs)
	local, release := f.register(r.runID)
	defer func() { release(r.closeEvent != nil) }()
	r.local = local
	out, err := r.execute()
	r.answerInline() // the run stopped before the next task: none goes out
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
		deadline = runTimeoutFrom(in, a).Add(d)
	}
	if exp := executionExpiration(in, a); !exp.IsZero() {
		if deadline.IsZero() || !deadline.Before(exp) {
			deadline, expires = exp, true
		}
	}
	return deadline, expires
}

// runTimeoutFrom is when a run's run timeout starts to count: at its start
// plus the backoff before its first task, or for a reset run at the reset,
// as on a Temporal server (RefreshExpirationTimeoutTask).
func runTimeoutFrom(in StartInput, a *historypb.WorkflowExecutionStartedEventAttributes) time.Time {
	if in.Reset != nil {
		return in.StartTime
	}
	return in.StartTime.Add(a.GetFirstWorkflowTaskBackoff().AsDuration())
}

// executionExpiration is when a run's execution timeout ends it (zero:
// never): the expiration time its chain carries, or for a reset run its
// execution timeout from the reset, as on a Temporal server
// (RefreshExpirationTimeoutTask), which the runs after it carry.
func executionExpiration(in StartInput, a *historypb.WorkflowExecutionStartedEventAttributes) time.Time {
	if d := a.GetWorkflowExecutionTimeout().AsDuration(); in.Reset != nil && d > 0 {
		return in.StartTime.Add(d)
	}
	if e := a.GetWorkflowExecutionExpirationTime(); e != nil && !e.AsTime().IsZero() {
		return e.AsTime()
	}
	return time.Time{}
}

// runExpiration is a Temporal server's WorkflowRunExpirationTime of a run:
// its run timeout's end, not after its execution timeout's; zero when it
// has no run timeout.
func runExpiration(in StartInput, a *historypb.WorkflowExecutionStartedEventAttributes) time.Time {
	d := a.GetWorkflowRunTimeout().AsDuration()
	if d == 0 {
		return time.Time{}
	}
	at := runTimeoutFrom(in, a).Add(d)
	if exp := executionExpiration(in, a); !exp.IsZero() && at.After(exp) {
		at = exp
	}
	return at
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
	first, err := firstEvents(r.in, r.attrs)
	if err != nil {
		return Output{}, errHistory("first events: %v", err)
	}
	if r.in.Reset == nil {
		r.history = first
		r.histBytes = eventBytes(first[0])
	} else {
		r.apply(first, false)
		// As a Temporal server's reset (AddWorkflowTaskFailedEvent with
		// RESET_WORKFLOW), the run's workflow task attempts start again,
		// also after a retry that a worker started, whose failure the
		// history does not get.
		r.wtAttempt, r.closeAttempted, r.schedSticky = 1, false, false
		// As a Temporal server's reset (failInflightActivity), the
		// activities pending at the reset point are scheduled again at the
		// reset.
		for _, a := range r.acts {
			a.scheduledAt = r.in.StartTime
		}
	}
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
		r.apply(events, rec.Unstuck)
		if rec.Attempt > 0 {
			r.wtAttempt = rec.Attempt
		}
		r.rejectUpdates(rec.Rejected)
		r.k, r.lastSticky, r.lastStickyTimeout, r.bufferedUpTo = k, rec.Sticky, rec.StickyTimeout, rec.Buffered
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
	r.shareTaskState()
	r.afterRound = r.k > 0 // what came while the last recorded task ran waits now
	if r.k > 0 {
		r.log.Info("replayed recorded rounds", "rounds", r.k, "events", len(r.history),
			"pending_activities", len(r.acts), "timers", len(r.timers))
	}
	if r.closeEvent != nil {
		return r.finish()
	}
	if _, ok := r.ctx.GetCachedResultRaw("terminate"); ok {
		return r.terminated()
	}
	if r.k == 0 && r.wtAttempt == 1 && r.in.Reset != nil {
		// The reset scheduled a normal task, never a speculative one, and
		// the activities pending at the reset point go out at once. The
		// children it has not started and the signals and cancel requests
		// it has not sent come after the task's scheduled event, as the
		// transfer tasks of a Temporal server's reset run (workflowTask).
		r.forceTask, r.lateTransfers = true, true
		r.effects()
	}
	if r.k == 0 && r.wtAttempt == 1 && r.in.Reset == nil {
		// SignalWithStart's signal is event 2.
		if r.in.Signal != nil {
			r.carry = append(r.carry, r.inboxEvent(*r.in.Signal)...)
		}
		// A cron or retry run, and a delayed start, wait before the first
		// task. As on a Temporal server, a signal waits for it too
		// (IsWorkflowPendingOnWorkflowTaskBackoff); SignalWithStart's signal
		// to the run ends the wait (InboxMessage.SkipDelay), its own does not.
		if b := r.attrs.GetFirstWorkflowTaskBackoff().AsDuration(); b > 0 {
			r.skipDelay, r.inBackoff, r.idleChecks = false, true, true
			inputs, err := r.collect(r.in.StartTime.Add(b), false)
			r.skipDelay, r.inBackoff, r.idleChecks = false, false, false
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
			// The first task: a Temporal server schedules it when the run
			// starts, so what came since goes into it after its scheduled
			// event (dispatch).
		case r.wtAttempt > 1 || r.forceTask:
			// A retry goes out at once, as on a Temporal server (attempt 2
			// right after the failure, attempt 3 right after attempt 2
			// timed out, on the CLI's dev server).
			inputs, err = r.collect(time.Now(), false)
		default:
			r.idleChecks = true
			inputs, err = r.collect(time.Time{}, true)
			r.idleChecks = false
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

// errTerminated is how waits report that the run was terminated.
var errTerminated = errors.New("temporalcompat: the run was terminated")

// terminated ends the romancy instance of a run that a terminate closed:
// the run applies its parent close policy first (closeSteps), unless a
// reset terminated it (runRecord.ResetTerminated), whose run takes over
// the children.
func (r *run) terminated() (Output, error) {
	r.restedFinal()
	r.closeEvent = newEvent(time.Now(), &historypb.WorkflowExecutionTerminatedEventAttributes{})
	rr, err := readRecord[runRecord](r.ctx.Context(), r.s, runPath(r.ns, r.runID))
	if err != nil {
		return Output{}, fmt.Errorf("read run record: %v: %w", err, romancy.ErrRunAborted)
	}
	r.resetClose = rr != nil && rr.ResetTerminated
	if err := r.closeSteps(); err != nil {
		return Output{}, err
	}
	if err := r.s.CancelInstance(r.ctx.Context(), r.runID, "temporal: terminated"); err != nil && !errors.Is(err, storage.ErrWorkflowNotCancellable) {
		return Output{}, fmt.Errorf("mark cancelled: %v: %w", err, romancy.ErrRunAborted)
	}
	r.log.Info("run terminated: instance marked cancelled")
	return Output{Status: statusTerminated}, nil
}

// endOn ends the run on a wait's error: a deadline that passed closes the
// run with WorkflowExecutionTimedOut (round holds the events of a workflow
// task in flight, if any; carry is recorded with it); other errors end the
// run without an outcome.
func (r *run) endOn(err error, round []*historypb.HistoryEvent) (Output, error) {
	if errors.Is(err, errTerminated) {
		return r.terminated()
	}
	if errors.Is(err, errLimitTerminated) {
		return r.finish() // the driver terminated the run (limitTerminate)
	}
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
	if _, err := r.record(append(round, ev), "", &closeSpec{Status: statusTimedOut, Next: next}, nil, nil); err != nil {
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
	linkChildren(out)
	return out
}

func nextRunID(next *StartInput) string {
	if next == nil {
		return ""
	}
	return next.RunID
}

// apply appends recorded events and updates the execution state from them.
// unstuck is the round's Unstuck.
func (r *run) apply(events []*historypb.HistoryEvent, unstuck bool) {
	for _, e := range events {
		r.history = append(r.history, e)
		r.histBytes += eventBytes(e)
		r.nextID = e.GetEventId() + 1
		switch a := e.Attributes.(type) {
		case *historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes:
			r.schedAtt = max(a.WorkflowTaskScheduledEventAttributes.GetAttempt(), 1)
			// As on a Temporal server, the run stays sticky while the task
			// runs only if a worker took it from the sticky queue it names.
			r.schedSticky = a.WorkflowTaskScheduledEventAttributes.GetTaskQueue().GetKind() == enumspb.TASK_QUEUE_KIND_STICKY && !unstuck
		case *historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes:
			r.lastStarted = a.WorkflowTaskCompletedEventAttributes.GetStartedEventId()
			r.wtAttempt, r.closeAttempted = 1, false
		case *historypb.HistoryEvent_WorkflowTaskFailedEventAttributes:
			if a.WorkflowTaskFailedEventAttributes.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW {
				// A reset run's next task is attempt 1 on the normal queue,
				// as on a Temporal server (AddWorkflowTaskFailedEvent).
				r.wtAttempt, r.closeAttempted, r.schedSticky = 1, false, false
				break
			}
			if a.WorkflowTaskFailedEventAttributes.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
				// New events came while the task closed the workflow: a new
				// task with them at once, not a failed attempt. As on the
				// server, signals and updates wait while it runs.
				r.wtAttempt, r.forceTask, r.closeAttempted = 1, true, true
				break
			}
			r.closeAttempted = false
			if r.schedSticky {
				// As on a Temporal server (failWorkflowTask), a task that
				// fails while the run is sticky is not an attempt: the next
				// one goes to the normal queue as attempt 1.
				r.wtAttempt, r.forceTask = 1, true
				break
			}
			r.wtAttempt = r.schedAtt + 1
		case *historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes:
			r.closeAttempted = false
			if r.schedSticky || a.WorkflowTaskTimedOutEventAttributes.GetTimeoutType() == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START {
				// A task on a sticky queue that timed out, and one that no
				// worker started in time, are not attempts (failWorkflowTask):
				// the next one goes to the normal queue as attempt 1 (the
				// CLI's dev server, s3d).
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
			r.timerEnded(a.TimerFiredEventAttributes.GetTimerId(), a.TimerFiredEventAttributes.GetStartedEventId(), false)
		case *historypb.HistoryEvent_TimerCanceledEventAttributes:
			r.timerEnded(a.TimerCanceledEventAttributes.GetTimerId(), a.TimerCanceledEventAttributes.GetStartedEventId(), true)
		}
		r.applyChildEvent(e)
		r.applyUpdateEvent(e)
		if isClose(e.EventType) {
			r.closeEvent = e
		}
	}
	r.shareTaskState()
}

// shareTaskState lets the signal, update and history limit checks of this
// process read the run's workflow task state and the size and length of
// its recorded history (localRun).
func (r *run) shareTaskState() {
	if r.local != nil {
		r.local.wtAttempt.Store(r.wtAttempt)
		r.local.closeAttempted.Store(r.closeAttempted)
		r.local.histBytes.Store(r.histBytes)
		r.local.histCount.Store(r.nextID - 1)
	}
}

func (r *run) wtTimeout() time.Duration { return r.attrs.GetWorkflowTaskTimeout().AsDuration() }

// wtBuild is a workflow task's own events while it is out: the inputs it
// carries, its scheduled event, the inputs that came before a worker took
// it (late, which a Temporal server writes to the history as they come),
// and its started event. layout numbers them.
type wtBuild struct {
	carry          []*historypb.HistoryEvent // numbered
	late           []*historypb.HistoryEvent // not numbered
	sched, started *historypb.HistoryEvent
	// afterLate: the scheduled event comes after the late inputs. A
	// transient attempt's scheduled event is not in the history: a worker
	// that takes it after late inputs came gets a normal attempt 1 whose
	// scheduled event the server writes when it starts.
	afterLate bool
	// speculative: a task that only delivers updates. Its events are not in
	// the history until a late input converts it to a normal task, with its
	// scheduled event first (convertSpeculativeWorkflowTaskToNormal).
	speculative bool
	// s2sAt is when the task times out if no worker started it (zero:
	// never).
	s2sAt time.Time
	// newOnly: the task goes to its worker in the response to a heartbeat
	// (updateMessages).
	newOnly bool
	// stampLate: the server writes the task's started event only when the
	// task ends (a later attempt, or a speculative task still speculative),
	// with the identity and worker version stamp of what ends it
	// (lateStamp), not of the poll that took it. Set when a worker takes the
	// task (takeTask).
	stampLate bool
	// suggestSize and suggestCount are the size and length of history that
	// the started event's continue-as-new suggestion is worked out from
	// when a worker starts the task (startSuggestion).
	suggestSize, suggestCount int64
	events                    []*historypb.HistoryEvent // the round in flight, numbered
}

// lateStamp gives task b's started event, when the server writes it only
// as the task ends (stampLate), the identity and worker version stamp of
// what ends it: a completion's or a failure's, none for a timeout
// (AddWorkflowTaskTimedOutEvent), the history service's for a force close
// (FailWorkflowTask). The event is replaced, not changed: readers of the
// task in flight may hold it. It returns the started event.
func (r *run) lateStamp(b *wtBuild, identity string, stamp *commonpb.WorkerVersionStamp) *historypb.HistoryEvent {
	if !b.stampLate {
		return b.started
	}
	started := proto.Clone(b.started).(*historypb.HistoryEvent)
	a := started.GetWorkflowTaskStartedEventAttributes()
	a.Identity, a.WorkerVersion = identity, stamp //nolint:staticcheck // as the server
	b.events[len(b.events)-1], b.started = started, started
	return started
}

// written reports whether the task's scheduled event is in the history
// when the task starts.
func (b *wtBuild) written() bool { return !b.afterLate && (!b.speculative || len(b.late) > 0) }

// layout numbers the task's events from the run's next event ID on. The
// started event carries the size of the history written before it and, as
// on a Temporal server (getHistorySizeInfo), suggests continue-as-new from
// a size or a length on: a scheduled event that the start writes, or that
// is not written, counts in neither. The suggestion is worked out again
// with the limits when a worker starts the task (startSuggestion).
func (r *run) layout(b *wtBuild) {
	id := r.nextID + int64(len(b.carry))
	sched := proto.Clone(b.sched).(*historypb.HistoryEvent)
	events := slices.Clone(b.carry)
	lateAt := len(events)
	if b.afterLate {
		events = append(events, r.numbered(b.late, id)...)
		id += int64(len(b.late))
		sched.EventId = id
		events = append(events, sched)
	} else {
		sched.EventId = id
		events = append(events, sched)
		lateAt++
		events = append(events, r.numbered(b.late, id+1)...)
		id += int64(len(b.late))
	}
	id++
	// The events written before the task starts take their TaskIds now, in
	// order, before a reader sees them; a late input keeps its TaskId when
	// the next layout numbers it again.
	for i, e := range events {
		if e.TaskId != 0 || (e == sched && !b.written()) {
			continue
		}
		e.TaskId = nextTaskID()
		if j := i - lateAt; j >= 0 && j < len(b.late) {
			b.late[j].TaskId = e.TaskId
		}
	}
	size, count := r.histBytes, id
	for _, e := range events {
		size += eventBytes(e)
	}
	if !b.written() {
		size, count = size-eventBytes(sched), sched.EventId
	}
	started := proto.Clone(b.started).(*historypb.HistoryEvent)
	started.EventId = id
	a := started.GetWorkflowTaskStartedEventAttributes()
	a.ScheduledEventId, a.HistorySizeBytes = sched.EventId, size
	b.suggestSize, b.suggestCount = size, count
	a.SuggestContinueAsNew = r.startSuggestion(b)
	events = append(events, started)
	b.sched, b.started, b.events = sched, started, events
}

// full is the run's history with the round in flight.
func (r *run) full(b *wtBuild) []*historypb.HistoryEvent {
	full := make([]*historypb.HistoryEvent, 0, len(r.history)+len(b.events))
	return append(append(full, r.history...), b.events...)
}

// nextTaskQueue is the queue the next workflow task's scheduled event names
// (workflowTask): the sticky queue the worker that ran the previous task
// asked for, else the normal queue. stickyQ is that sticky queue while its
// worker polls it, where the task waits.
func (r *run) nextTaskQueue() (tq *taskqueuepb.TaskQueue, stickyQ string) {
	named := r.lastSticky
	if si, ok := r.f.stickyFor(r.runID); ok && r.lastStarted > 0 && si.lastStarted == r.lastStarted {
		named = si.queue
		if r.f.stickyWorkerAvailable(si.queue) {
			stickyQ = si.queue
		}
	}
	if named == "" {
		return &taskqueuepb.TaskQueue{Name: r.queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}, ""
	}
	return &taskqueuepb.TaskQueue{Name: named, Kind: enumspb.TASK_QUEUE_KIND_STICKY, NormalName: r.queue}, stickyQ
}

// workflowTask hands one workflow task to the worker and records the round.
func (r *run) workflowTask() (err error) {
	// As on a Temporal server (AddWorkflowTaskScheduledEvent), a task that
	// carries new events is not transient: inputs that came while the last
	// attempt ran make this one attempt 1.
	if r.wtAttempt > 1 && len(r.carry) > 0 {
		r.wtAttempt = 1
		r.shareTaskState()
	}
	now := time.Now().UTC()
	// The worker that ran the previous task gets this one on its sticky queue
	// with a partial history. The event names the queue that worker asked
	// for even when the task goes to the normal queue instead (a new owner
	// after a takeover, a worker that shut down): Temporal names it too and
	// hands the task to the normal queue at once when the sticky worker is
	// gone (12ms after the activity completed in s2 on the CLI's dev server).
	// As on a Temporal server (stickyWorkerAvailable), the task waits on
	// the sticky queue only while its worker polls it.
	tq, stickyQ := r.nextTaskQueue()
	named := tq.GetKind() == enumspb.TASK_QUEUE_KIND_STICKY
	sched := newEvent(now, &historypb.WorkflowTaskScheduledEventAttributes{
		TaskQueue:           tq,
		StartToCloseTimeout: durationpb.New(r.wtTimeout()),
		Attempt:             r.wtAttempt,
	})
	// As on a Temporal server, a task that a completion asked for as a
	// heartbeat keeps the original scheduled time of the one before it.
	if !r.heartbeat || r.origScheduled == nil {
		r.origScheduled = sched.EventTime
	}
	newOnly := r.heartbeat && r.inline != nil
	r.heartbeat = false
	// A task that only delivers updates is speculative: a Temporal server
	// keeps none of its events when the worker only rejects them.
	speculative := len(r.admitted) > 0 && len(r.carry) == 0 && r.wtAttempt == 1 && !r.forceTask && r.lastStarted > 0
	b := &wtBuild{
		carry: r.numbered(r.carry, r.nextID), sched: sched,
		started:   newEvent(now, &historypb.WorkflowTaskStartedEventAttributes{RequestId: uuid.NewString()}),
		afterLate: r.wtAttempt > 1, speculative: speculative, newOnly: newOnly,
	}
	// As on a Temporal server (TaskQueueScheduleToStartTimeout), a task
	// scheduled while the run is sticky times out if no worker starts it in
	// the sticky schedule-to-start timeout, from either queue, and so does a
	// speculative one in 5s, also once an input made it a normal task.
	switch {
	case named:
		b.s2sAt = sched.EventTime.AsTime().Add(r.lastStickyTimeout)
	case speculative:
		b.s2sAt = sched.EventTime.AsTime().Add(speculativeScheduleToStart)
	}
	r.layout(b)
	if r.lateTransfers {
		// The change that scheduled the task came before the last round's
		// transfers (collect): their outcomes come before a worker takes
		// the task, which they make a normal one, or, when the task started
		// in that change (inline), while its worker has it (dispatch).
		r.lateTransfers = false
		if r.inline != nil {
			r.heldTransfers = true
		} else {
			out, err := r.transfers()
			if err == nil {
				err = r.checkLate(b, out)
			}
			if err != nil {
				return err
			}
			if len(out) > 0 {
				b.late, b.speculative = append(b.late, out...), false
				r.layout(b)
			}
		}
	}
	msgs, err := r.updateMessages(b.started.EventId, b.newOnly)
	if err != nil {
		return err
	}

	if r.wtAttempt > 1 {
		if _, err := wtRetryActivity.Execute(r.ctx, wtRetry{Next: r.wtAttempt + 1},
			romancy.WithActivityID(wtRetryID(r.k+1, r.wtAttempt))); err != nil {
			return err
		}
	}
	res, it, err := r.dispatch(b, stickyQ, msgs)
	// Inputs that came before a worker took the task are in it now, and a
	// speculative task with any is a normal one.
	round, sched, started, id := b.events, b.sched, b.started, b.started.EventId+1
	speculative = speculative && len(b.late) == 0
	taken := r.f.queueTaken(it)
	r.taskUnstuck = named && taken != "" && taken != tq.GetName()
	// The task ends when this function returns, after the worker's answer:
	// a response for it then finds nothing.
	defer r.f.endWT(it)
	if err != nil {
		if errors.Is(err, errRunTimedOut) {
			// The run timed out with the task in flight: the timeout
			// closes the run after the task's events (forceClosed), and
			// the worker's response finds nothing.
			closing, ferr := r.forceClosed(b, taken != "", speculative)
			if ferr != nil {
				return ferr
			}
			_, err = r.endOn(err, closing)
		}
		return err
	}
	if res.schedTimedOut {
		// As the server's timer queue: the timeout, with the events of a
		// speculative task it writes, and the scheduled event of the task
		// that replaces it are a change to the run.
		written := r.forceClosedTask(b, false, speculative)
		if reason := r.changeOverLimit(written, int64(len(round)-1-len(written))+2); reason != "" {
			return r.terminateUntaken(b, reason)
		}
		return r.scheduleToStartTimedOut(round[:len(round)-1], sched, started.EventId)
	}
	// The worker's RPC returns once its response is handled: with the
	// error that stopped the run, or with refused when the server refused
	// a command and the run went on.
	ack := res.ack
	var refused error
	answer := func(err error) {
		if ack != nil {
			r.answered()
			ack <- err
			ack = nil
		}
	}
	defer func() {
		if err != nil {
			answer(err)
		}
		answer(refused)
	}()
	r.forceTask = false
	retryLater := func() {
		r.wtAttempt++ // recorded by wtRetry before this attempt went out
		// A started task closed: as on a Temporal server, the workflow is
		// not closing any more (UpdateWorkflowTask).
		r.closeAttempted = false
		r.shareTaskState()
	}
	// failTask records the task's failure: the worker's (u is nil), or the
	// server's, which does u to updates (taskFailedUpdates).
	failTask := func(cause enumspb.WorkflowTaskFailedCause, failure *failurepb.Failure, identity, checksum string, u *roundUpdates) error {
		// As the server's UpdateWorkflowExecutionAsActive: past a history
		// limit, with the failed event (not written for a transient
		// attempt) and the inputs that came meanwhile, which the scheduled
		// event of the next task flushes, the run is terminated instead.
		last := id
		if r.wtAttempt > 1 && cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
			last = sched.EventId - 1
		}
		// The next task is not transient after a sticky task, or after an
		// UNHANDLED_COMMAND failure: its scheduled event is written then.
		newTask := (named && !r.taskUnstuck) || cause == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND
		if reason, err := r.completionOverLimit(b, speculative, last, newTask, false); err != nil || reason != "" {
			if err == nil {
				refused, err = serviceerror.NewInvalidArgument(reason), r.forceTerminate(b, true, speculative, reason)
			}
			return err
		}
		ev := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
			ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
			Cause: cause, Failure: failure, Identity: identity,
			BinaryChecksum: checksum, //nolint:staticcheck // as the server
		})
		ev.EventId = id
		r.f.forgetSticky(r.runID)
		if r.wtAttempt == 1 || cause == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
			// The first failure is recorded; later attempts are transient,
			// as on a Temporal server (the SDK does not even report them).
			_, err := r.record(append(round, ev), "", nil, nil, u)
			return err
		}
		retryLater()
		return nil
	}
	if res.forceClosed {
		return r.forceCloseBuffered(b, retryLater)
	}
	for {
		switch {
		case res.completed != nil:
			c := res.completed
			if r.heartbeatTimedOut(c, it) {
				started = r.lateStamp(b, "", nil)
				// As on a Temporal server, a run that only heartbeated its
				// task for WorkflowTaskHeartbeatTimeout: the task times out
				// instead, and the next one is scheduled on the normal
				// queue, started for the worker when it asked for the next
				// task, which it does not get: it hears NotFound.
				r.log.Warn("workflow task heartbeat timed out: the task times out",
					"since", it.origScheduled.AsTime().Format(time.RFC3339Nano))
				notFound := serviceerror.NewNotFound(msgWTHeartbeatTimeout)
				if c.GetReturnNewWorkflowTask() {
					r.inline = &inlineTask{ack: ack, identity: c.GetIdentity(), stamp: inlineStamp(c), answer: notFound}
					ack = nil
				} else {
					refused = notFound
				}
				if err := r.taskTimedOut(round, sched, started, id, retryLater); err != nil {
					return err
				}
				// The server still takes the completion's answers to
				// queries; the queries it does not answer wait for the
				// next task, which is scheduled (handleBufferedQueries).
				r.f.answerQueries(r.wfID, r.runID, c.GetQueryResults(), true)
				return nil
			}
			started = r.lateStamp(b, c.GetIdentity(), c.GetWorkerVersionStamp()) //nolint:staticcheck // as the server
			done := newEvent(time.Now(), completedAttrs(c, sched.EventId, started.EventId))
			done.EventId = id
			tm := r.taskMessages(c.GetMessages())
			cmdEvents, closing, err := r.commandEvents(c, tm, done.EventId, done.EventTime.AsTime(), id+1)
			if err != nil {
				if errors.Is(err, romancy.ErrRunAborted) {
					return err
				}
				// A refused completion clears the run's mutable state on a
				// Temporal server, whether it fails the task
				// (failWorkflowTask) or returns its error: the queries the
				// registry holds fail with ErrBufferedQueryCleared, and
				// the completion's answers to them are not taken.
				r.f.clearQueries(r.runID)
				refusal, dropped, rerr := r.refuseTask(err, c, round, sched, started, id, failTask)
				if refused == nil { // else failTask terminated the run past a history limit
					refused = refusal
				}
				if !dropped {
					return rerr
				}
				// The server dropped the response: the task stays started
				// until it times out, and a response sent again (the SDK
				// retries an Unknown answer) is handled again. The task
				// takes responses again before the worker hears this one's
				// answer.
				r.f.rearmWT(it)
				answer(refused)
				refused = nil
				startedTask := func() []*historypb.HistoryEvent { return r.forceClosedTask(b, true, false) }
				if res, err = r.rewait(it, started.GetEventTime().AsTime(), startedTask); err != nil {
					if errors.Is(err, errRunTimedOut) {
						closing, ferr := r.forceClosed(b, true, false)
						if ferr != nil {
							return ferr
						}
						_, err = r.endOn(err, closing)
					}
					return err
				}
				ack = res.ack
				continue
			}
			sticky := ""
			if !r.f.opts.NoSticky && closing == nil {
				sticky = c.GetStickyAttributes().GetWorkerTaskQueue().GetName()
				r.stickyTimeout = c.GetStickyAttributes().GetScheduleToStartTimeout().AsDuration()
			}
			if speculative && len(c.GetCommands()) == 0 && len(cmdEvents) == 0 && !c.GetForceCreateNewWorkflowTask() && r.discardable(c) {
				n, err := r.newInputs(false)
				if err != nil {
					return err
				}
				if n == 0 {
					if err := r.dropSpeculative(sticky, &tm.out, res.reply); err != nil {
						return err
					}
					due, err := r.answerQueries(c, false)
					if err != nil {
						return err
					}
					// The task the server schedules then (an update that came
					// meanwhile) goes to the worker in the response.
					if c.GetReturnNewWorkflowTask() && due {
						r.inline = &inlineTask{ack: ack, reply: res.reply, identity: c.GetIdentity(), stamp: inlineStamp(c)}
						ack = nil
					}
					return nil
				}
			}
			var alt *unhandledRound
			if closing != nil {
				ev := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
					ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
					Cause:    enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND,
					Failure:  serverFailure(refusal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND, nil), false),
					Identity: c.GetIdentity(),
					// As the server's failWorkflowTask.
					BinaryChecksum: c.GetBinaryChecksum(), //nolint:staticcheck
				})
				ev.EventId = id
				alt = &unhandledRound{events: append(slices.Clone(round), ev), u: r.taskFailedUpdates()}
				// As the server's hasBufferedEventsOrMessages, which counts
				// buffered events only: an update that came meanwhile does not
				// keep the workflow from closing (the close aborts it).
				n, err := r.newInputs(false)
				if err != nil {
					return err
				}
				if n > 0 {
					// The server's rule: a task that closes the workflow while
					// new events wait fails, and a new task delivers them.
					r.log.Info("workflow task closed the workflow while new events waited: UNHANDLED_COMMAND", "new_inputs", n)
					if reason, err := r.completionOverLimit(b, speculative, id, true, false); err != nil || reason != "" {
						if err == nil {
							refused, err = serviceerror.NewInvalidArgument(reason), r.forceTerminate(b, true, speculative, reason)
						}
						return err
					}
					r.f.forgetSticky(r.runID)
					r.f.clearQueries(r.runID) // as failWorkflowTask clears the run's mutable state
					refused = unhandledRefusal()
					_, err := r.record(alt.events, "", nil, nil, alt.u)
					return err
				}
			}
			if closing == nil {
				newTask := c.GetForceCreateNewWorkflowTask() || slices.ContainsFunc(cmdEvents, func(e *historypb.HistoryEvent) bool {
					return e.GetEventType() == enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED
				})
				if reason, err := r.completionOverLimit(b, speculative, id+int64(len(cmdEvents)), newTask, c.GetReturnNewWorkflowTask()); err != nil || reason != "" {
					if err == nil {
						refused, err = serviceerror.NewInvalidArgument(reason), r.forceTerminate(b, true, speculative, reason)
					}
					return err
				}
			}
			round = append(round, done)
			round = append(round, cmdEvents...)
			closed, err := r.record(round, sticky, closing, alt, &tm.out)
			if err != nil {
				return err
			}
			if closing != nil && !closed {
				// A message reached the inbox before the round was recorded.
				r.f.forgetSticky(r.runID)
				r.f.clearQueries(r.runID) // as failWorkflowTask clears the run's mutable state
				refused = unhandledRefusal()
				return nil
			}
			if sticky != "" {
				r.f.setSticky(r.runID, sticky, started.EventId)
			}
			r.forceTask = r.forceTask || c.GetForceCreateNewWorkflowTask() ||
				// As on a Temporal server (activityNotStartedCancelled), a
				// cancel request that canceled an activity no worker had
				// started schedules the next task, which delivers it.
				slices.ContainsFunc(cmdEvents, func(e *historypb.HistoryEvent) bool {
					return e.GetEventType() == enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED
				})
			r.heartbeat = c.GetForceCreateNewWorkflowTask()
			r.effects()
			due, err := r.answerQueries(c, closing != nil)
			if err != nil {
				return err
			}
			if c.GetReturnNewWorkflowTask() && due {
				// The RPC returns once the next task is started for its
				// worker (dispatch).
				r.inline = &inlineTask{ack: ack, reply: res.reply, identity: c.GetIdentity(), stamp: inlineStamp(c)}
				ack = nil
			}
		case res.failed != nil:
			r.log.Warn("workflow task failed", "attempt", r.wtAttempt, "cause", res.failed.GetCause().String(),
				"failure", res.failed.GetFailure().GetMessage())
			started = r.lateStamp(b, res.failed.GetIdentity(), res.failed.GetWorkerVersion())                                              //nolint:staticcheck // as the server
			return failTask(res.failed.GetCause(), res.failed.GetFailure(), res.failed.GetIdentity(), res.failed.GetBinaryChecksum(), nil) //nolint:staticcheck // as the server
		case res.timedOut:
			started = r.lateStamp(b, "", nil)
			// As the server's timer queue: the timeout (a transient
			// attempt's is not written), the inputs that came meanwhile and
			// the scheduled event of a task that is not transient (one
			// after a sticky task's, or after inputs) are a change to the
			// run.
			last := id
			if r.wtAttempt > 1 {
				last = sched.EventId - 1
			}
			if reason, err := r.completionOverLimit(b, speculative, last, named && !r.taskUnstuck, false); err != nil || reason != "" {
				if err == nil {
					err = r.forceTerminate(b, true, speculative, reason)
				}
				return err
			}
			return r.taskTimedOut(round, sched, started, id, retryLater)
		}
		return nil
	}
}

// forceClosed is the round of a workflow task in flight when the run closes
// under it, as a Temporal server writes it (failWorkflowTask with
// FORCE_CLOSE_COMMAND, then FlushBufferedEvents): the task's events the
// server persisted, which leaves out the started event of a task no worker
// took and the scheduled and started events of a transient attempt or of a
// speculative task no worker took; a WorkflowTaskFailed for a task a
// worker took, unless it is transient (the server writes a speculative
// task's scheduled and started events first); then the inputs that came
// meanwhile.
func (r *run) forceClosed(b *wtBuild, taken, speculative bool) ([]*historypb.HistoryEvent, error) {
	in, err := r.inputsNow()
	if err != nil {
		return nil, err
	}
	return r.withInputs(r.forceClosedTask(b, taken, speculative), in), nil
}

// forceClosedTask is the part of forceClosed's round that the task makes.
func (r *run) forceClosedTask(b *wtBuild, taken, speculative bool) []*historypb.HistoryEvent {
	evs := []*historypb.HistoryEvent{}
	switch {
	case r.wtAttempt > 1:
		// What came before its scheduled event, which is not written.
		evs = append(evs, b.events[:len(b.carry)+len(b.late)]...)
	case !taken && speculative:
	case !taken:
		evs = append(evs, b.events[:len(b.events)-1]...)
	default:
		evs = append(evs, b.events...)
		if b.stampLate {
			// The force close writes a speculative task's started event
			// (FailWorkflowTask): the history service's.
			started := proto.Clone(b.started).(*historypb.HistoryEvent)
			a := started.GetWorkflowTaskStartedEventAttributes()
			a.Identity, a.WorkerVersion = identityHistoryService, nil //nolint:staticcheck // as the server
			evs[len(evs)-1] = started
		}
		failed := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
			ScheduledEventId: b.sched.EventId, StartedEventId: b.started.EventId,
			Cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_FORCE_CLOSE_COMMAND, Identity: identityHistoryService,
		})
		failed.EventId = b.started.EventId + 1
		evs = append(evs, failed)
	}
	return evs
}

// scheduleToStartTimedOut records a workflow task that no worker started in
// its schedule-to-start timeout (wtBuild.s2sAt), as a Temporal server does
// (AddWorkflowTaskScheduleToStartTimeoutEvent): the task's events but the
// started one, and the timeout in its place. The run is not sticky any more,
// and a new task goes to the normal queue at once, as attempt 1.
func (r *run) scheduleToStartTimedOut(round []*historypb.HistoryEvent, sched *historypb.HistoryEvent, id int64) error {
	r.log.Warn("workflow task not started in its schedule-to-start timeout", "queue", sched.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue().GetName())
	ev := newEvent(time.Now(), &historypb.WorkflowTaskTimedOutEventAttributes{
		ScheduledEventId: sched.EventId, TimeoutType: enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START,
	})
	ev.EventId = id
	r.f.forgetSticky(r.runID)
	_, err := r.record(append(round, ev), "", nil, nil, nil)
	return err
}

// taskTimedOut records a workflow task that timed out: the first attempt's
// timeout is recorded, a later one's is transient.
func (r *run) taskTimedOut(round []*historypb.HistoryEvent, sched, started *historypb.HistoryEvent, id int64, retryLater func()) error {
	r.log.Warn("workflow task timed out", "attempt", r.wtAttempt)
	ev := newEvent(time.Now(), &historypb.WorkflowTaskTimedOutEventAttributes{
		ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
		TimeoutType: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
	})
	ev.EventId = id
	r.f.forgetSticky(r.runID)
	if r.wtAttempt == 1 {
		_, err := r.record(append(round, ev), "", nil, nil, nil)
		return err
	}
	retryLater()
	return nil
}

// inlineRequestID is the request ID of a workflow task's started event when
// the task goes to its worker in the response to the completion of the
// last one, as a Temporal server writes it.
const inlineRequestID = "request-from-RespondWorkflowTaskCompleted"

// msgWTHeartbeatTimeout is a Temporal server's answer to a heartbeat after
// WorkflowTaskHeartbeatTimeout.
const msgWTHeartbeatTimeout = "workflow task heartbeat timeout"

// inlineTask is a worker's completion of a workflow task that asked for the
// next one (ReturnNewWorkflowTask) while one is due: a Temporal server
// starts the task it schedules then for that worker and returns it in the
// response. answer is what the RPC returns instead: NotFound after a
// heartbeat timeout, which starts the task without telling the worker.
type inlineTask struct {
	ack      chan error
	reply    *workflowservice.RespondWorkflowTaskCompletedResponse
	identity string
	stamp    *commonpb.WorkerVersionStamp // the started event's worker version (inlineStamp)
	answer   error
}

// answerInline returns the completion's RPC that waited for the next task
// (run.inline): with the task, once dispatch put it in the reply, else
// without one.
func (r *run) answerInline() {
	if r.inline == nil {
		return
	}
	r.answered()
	r.inline.ack <- r.inline.answer
	r.inline = nil
}

// taskDue reports whether a Temporal server's completion schedules the next
// workflow task at once (newWorkflowTaskType): a heartbeat, inputs that
// came while the task ran, or updates to deliver.
func (r *run) taskDue() (bool, error) {
	if r.forceTask || r.wtAttempt > 1 || len(r.admitted) > 0 {
		return true, nil
	}
	n, err := r.newInputs(true)
	return n > 0, err
}

// answerQueries hands the QueryResults of a completion that is written to
// the run's query registry (Frontend.answerQueries) and reports whether the
// next workflow task is due. As on a Temporal server (handleBufferedQueries
// with newWorkflowTask), the queries the completion did not answer wait
// for that task, or are unblocked when none is due: none is after a
// completion that closed the run. When no query waits and the worker asked
// for no task, whether one is due does not matter: a query that comes now
// waits for the next task, or for the run to wait for inputs with none
// taken (restIdle).
func (r *run) answerQueries(c *workflowservice.RespondWorkflowTaskCompletedRequest, closing bool) (due bool, err error) {
	if closing {
		r.f.answerQueries(r.wfID, r.runID, c.GetQueryResults(), false)
		return false, nil
	}
	if !c.GetReturnNewWorkflowTask() && !r.f.holdsQueries(r.runID) {
		return false, nil
	}
	if due, err = r.taskDue(); err != nil {
		return false, err
	}
	r.f.answerQueries(r.wfID, r.runID, c.GetQueryResults(), due)
	return due, nil
}

// heartbeatTimedOut reports whether a completion only heartbeats the task
// (ForceCreateNewWorkflowTask, with no commands or messages) past
// WorkflowTaskHeartbeatTimeout since the scheduled time of the task the
// heartbeats began with.
func (r *run) heartbeatTimedOut(c *workflowservice.RespondWorkflowTaskCompletedRequest, it *wtItem) bool {
	if !c.GetForceCreateNewWorkflowTask() || len(c.GetCommands()) > 0 || len(c.GetMessages()) > 0 {
		return false
	}
	orig := it.origScheduled
	return orig != nil && orig.AsTime().UnixNano() > 0 && time.Now().After(orig.AsTime().Add(r.f.opts.WorkflowTaskHeartbeatTimeout))
}

// refuseTask handles a completed workflow task whose commands the server
// refuses, as a Temporal server's RespondWorkflowTaskCompleted does: the
// worker hears InvalidArgument. The first attempt fails with a server
// failure, and a command over a size limit terminates the workflow too. A
// later attempt, and a task the server refuses outright (an invalid
// command sequence, a wrapped validator error), records nothing: dropped,
// the task stays started. It returns what the worker hears.
func (r *run) refuseTask(err error, c *workflowservice.RespondWorkflowTaskCompletedRequest, round []*historypb.HistoryEvent,
	sched, started *historypb.HistoryEvent, id int64,
	failTask func(enumspb.WorkflowTaskFailedCause, *failurepb.Failure, string, string, *roundUpdates) error,
) (refused error, dropped bool, _ error) {
	cause, terminate, drop, reason := enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNSPECIFIED, false, false, err
	var bad *badCommand
	if errors.As(err, &bad) {
		cause, terminate, drop = bad.cause, bad.terminate, bad.drop
		if bad.msg == "" {
			reason = nil
		}
	}
	msg := refusal(cause, reason)
	if drop {
		msg = err.Error()
	}
	r.log.Warn("workflow task completed with a command that is refused", "attempt", r.wtAttempt, "error", msg, "terminate", terminate)
	refused = serviceerror.NewInvalidArgument(msg)
	if bad != nil && bad.answer != nil {
		refused = taskAnswer{bad.answer}
	}
	if drop {
		// The server returns the error as it is: clearing its workflow
		// context aborts the updates with a retryable error, which admits
		// them again, as if nothing happened to them.
		return refused, true, nil
	}
	// The server fails the task: first it aborts the updates the task
	// delivered (taskFailedUpdates), then for a later attempt it drops the
	// task ("drop this workflow task if it keeps failing"), before it
	// fails or terminates anything.
	aborts := r.taskFailedUpdates()
	if r.wtAttempt > 1 && cause != enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
		return refused, true, r.abortApart(aborts)
	}
	if !terminate {
		return refused, false, failTask(cause, serverFailure(msg, false), c.GetIdentity(), c.GetBinaryChecksum(), aborts) //nolint:staticcheck // as the server
	}
	failed := newEvent(time.Now(), &historypb.WorkflowTaskFailedEventAttributes{
		ScheduledEventId: sched.EventId, StartedEventId: started.EventId,
		Cause: cause, Failure: serverFailure(msg, false), Identity: c.GetIdentity(),
		BinaryChecksum: c.GetBinaryChecksum(), //nolint:staticcheck // as the server
	})
	failed.EventId = id
	// The events that came while the task ran come before the end, as the
	// server flushes its buffered events before it terminates.
	inputs, err := r.collect(time.Now(), false)
	if err != nil && !errors.Is(err, errRunTimedOut) {
		return refused, false, err
	}
	events := append(append(round, failed), r.numbered(inputs, id+1)...)
	term := newEvent(failed.GetEventTime().AsTime(), &historypb.WorkflowExecutionTerminatedEventAttributes{
		Reason: msg, Identity: identityHistoryService,
	})
	term.EventId = id + 1 + int64(len(inputs))
	r.f.forgetSticky(r.runID)
	_, err = r.record(append(events, term), "", &closeSpec{Status: statusTerminated}, nil, aborts)
	return refused, false, err
}

// unhandledRefusal is what the worker hears when its task closed the
// workflow while new events waited: the server answers every task it fails
// with InvalidArgument, and the SDK then drops the workflow from its cache.
func unhandledRefusal() error {
	return serviceerror.NewInvalidArgument(refusal(enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND, nil))
}

// closeRefused is the refusal of a command that closes the workflow. A
// Temporal server first checks that nothing came while the task ran: if
// something did, the task fails with UNHANDLED_COMMAND instead, and a new
// task delivers it. An update does not count (hasBufferedEventsOrMessages
// counts buffered events only).
func (r *run) closeRefused(err error) error {
	n, perr := r.newInputs(false)
	if perr != nil {
		return perr
	}
	if n > 0 {
		return &badCommand{cause: enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND}
	}
	return err
}

// newInputs counts the inputs that arrived while the task ran: activity
// outcomes, due timers, inbox messages (updates only with updates). They
// are not taken yet.
func (r *run) newInputs(updates bool) (int, error) {
	n := len(r.done) + len(r.held)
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
	for _, m := range pending {
		if updates || !isUpdateMessage(m.Data) {
			n++
		}
	}
	return n, nil
}

// isUpdateMessage reports whether an inbox message is an update request.
func isUpdateMessage(data []byte) bool {
	var m struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal(data, &m) == nil && m.Kind == "update"
}

// manyUpdates reports whether the run has as many updates in flight and
// completed as make a Temporal server suggest continue-as-new
// (registry.SuggestContinueAsNew).
func (r *run) manyUpdates() bool {
	at := r.f.updateLimits().suggestAt
	return at > 0 && len(r.updates)+len(r.completedUpdates) >= at
}

// discardSpeculativeMaxEvents is the server's
// DiscardSpeculativeWorkflowTaskMaximumEventsCount.
const discardSpeculativeMaxEvents = 10

// discardable reports whether the server may drop a speculative task the
// worker answered with rejections only (skipWorkflowTaskCompletedEvent),
// for the events it delivered after the last completed task: none, or with
// the DiscardSpeculativeWorkflowTaskWithEvents capability (which the SDK
// has) no more than discardSpeculativeMaxEvents. The task's own events do
// not count: the server's next event ID does not move for them.
func (r *run) discardable(c *workflowservice.RespondWorkflowTaskCompletedRequest) bool {
	interleaved := r.nextID - (r.lastStarted + 2)
	if c.GetCapabilities().GetDiscardSpeculativeWorkflowTaskWithEvents() {
		return interleaved <= discardSpeculativeMaxEvents
	}
	return interleaved <= 0
}

// dropSpeculative records a speculative task the worker answered with
// rejections only. The round has no events, and the worker is told to
// forget the task's scheduled and started events (ResetHistoryEventId), as
// a Temporal server does: the history stays as it was.
func (r *run) dropSpeculative(sticky string, u *roundUpdates, reply *workflowservice.RespondWorkflowTaskCompletedResponse) error {
	if _, err := r.record(nil, sticky, nil, nil, u); err != nil {
		return err
	}
	r.log.Info("speculative workflow task dropped: the worker only rejected updates", "rejected", u.rejected)
	if sticky != "" {
		r.f.setSticky(r.runID, sticky, r.lastStarted)
	}
	if reply != nil {
		reply.ResetHistoryEventId = r.lastStarted
	}
	return nil
}

// dispatch puts the task on the worker's sticky queue with the events it
// has not seen when the worker of this process completed the previous
// task, and on the normal queue with the full history otherwise. Until a
// worker takes it, the inputs that come go into it, as a Temporal server
// writes them before the task's started event (wtBuild).
func (r *run) dispatch(b *wtBuild, stickyQ string, msgs []*protocolpb.Message) (wtResult, *wtItem, error) {
	token := fmt.Sprintf(`{"k":"wt","wf":%q,"run":%q,"e":%d,"a":%d,"n":%q}`,
		r.wfID, r.runID, b.started.EventId, r.wtAttempt, uuid.NewString()[:8])
	it := &wtItem{
		token: token, runID: r.runID, started: b.started, full: r.full(b), baseLen: len(r.history), baseBytes: r.histBytes,
		taken: make(chan struct{}), result: make(chan wtResult), gone: make(chan struct{}),
		takeReq: make(chan takeRequest), origScheduled: r.origScheduled, speculative: b.speculative,
		resp: &workflowservice.PollWorkflowTaskQueueResponse{
			TaskToken:                  []byte(token),
			WorkflowExecution:          &commonpb.WorkflowExecution{WorkflowId: r.wfID, RunId: r.runID},
			WorkflowType:               r.attrs.GetWorkflowType(),
			PreviousStartedEventId:     r.lastStarted,
			StartedEventId:             b.started.EventId,
			Attempt:                    r.wtAttempt,
			WorkflowExecutionTaskQueue: &taskqueuepb.TaskQueue{Name: r.queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			ScheduledTime:              b.sched.GetEventTime(),
			Messages:                   msgs,
		},
	}
	q, kind, partial := r.queue, "full", stickyQ != ""
	if partial {
		q, kind = stickyQ, "partial"
	}
	inline := r.inline
	r.inline = nil
	var eager *eagerClaim
	if inline == nil && r.k == 0 && r.wtAttempt == 1 && r.in.Reset == nil {
		eager = r.f.takeEager(r.runID)
	}
	switch {
	case inline != nil:
		// As on a Temporal server, the task goes to its worker in the
		// response to the completion of the last one, with the events since
		// that one's started event: sticky execution is on for it.
		kind, partial = "inline", !r.f.opts.NoSticky
		b.started.GetWorkflowTaskStartedEventAttributes().RequestId = inlineRequestID
	case eager != nil:
		// The first task of a start that asked for it eagerly goes to the
		// starter (eagerClaim). A Temporal server starts it in the start's
		// transaction, with the start's request ID, before any of the run's
		// history is written: its history size is 0.
		kind = "eager"
		a := b.started.GetWorkflowTaskStartedEventAttributes()
		a.RequestId, a.HistorySizeBytes = eager.requestID, 0
		b.suggestSize, b.suggestCount = 0, b.started.GetEventId()
		a.SuggestContinueAsNew = r.startSuggestion(b)
	}
	events := r.taskEvents(it.full, partial)
	it.setHistory(events)
	r.f.addWT(it)
	// The task is out of flight once it has an outcome. Its gone stays
	// open: the caller ends the task (endWT), after it may have taken it
	// back for another response (rearmWT, rewait).
	defer r.f.dropWT(it)
	queue := r.f.wtQueue(q)
	if inline == nil && eager == nil {
		queue.push(it)
	}
	defer func() { queue.remove(it) }()
	r.log.Info("workflow task", "k", r.k+1, "attempt", r.wtAttempt, "history", kind, "events", len(events),
		"first", events[0].EventId, "previous_started", r.lastStarted, "started", b.started.EventId, "queue", q)

	var s2sC, timeoutC, deadlineC <-chan time.Time
	if !b.s2sAt.IsZero() {
		t := time.NewTimer(time.Until(b.s2sAt))
		defer t.Stop()
		s2sC = t.C
	}
	if !r.deadline.IsZero() {
		t := time.NewTimer(time.Until(r.deadline))
		defer t.Stop()
		deadlineC = t.C
	}
	// While no worker has the task, activity outcomes, timers and inbox
	// messages go into it; once one has it, they wait for the next task.
	taken, takeC, doneC := it.taken, it.takeReq, r.done
	var wakeC <-chan struct{} // an inbox message was published in this process
	var freezeC <-chan freezeReq
	if r.local != nil {
		wakeC, freezeC = r.local.wake, r.local.freeze
	}
	// Once a worker has the task (and it is not speculative), the inputs
	// that come for the next one are counted (bufferFull) on the inbox
	// pokes and at each tick, and the requests that poke wait for the
	// count (localRun.tallying).
	var bufC <-chan struct{}
	var tally *bufferTally
	forcing := false // the task is force closed: forceCloseBuffered stops tallying
	buffering := func() {
		wakeC = nil
		tally = &bufferTally{after: r.inboxSeq}
		if r.local != nil {
			bufC = r.local.wake
			r.local.tallying.Store(true)
		}
	}
	stopTallying := func() {
		bufC, tally = nil, nil
		if r.local != nil {
			r.local.tallying.Store(false)
		}
	}
	defer func() {
		if !forcing {
			stopTallying()
		}
	}()
	// overBuffer reports whether more waits for the next task than a
	// Temporal server buffers, once the driver took the task back from its
	// worker for that; a response that claimed the task first goes on.
	overBuffer := func() (bool, error) {
		full, err := r.bufferFull(tally)
		if err != nil || !full {
			return false, err
		}
		if r.f.claimWT(it.resp.TaskToken) == nil {
			stopTallying()
			return false, nil
		}
		forcing = true
		return true, nil
	}
	var timerC <-chan time.Time
	var lateTimer *time.Timer
	armTimer := func() {
		if lateTimer != nil {
			lateTimer.Stop()
		}
		timerC = nil
		if at, ok := r.nextTimer(); ok && takeC != nil {
			lateTimer = time.NewTimer(time.Until(at))
			timerC = lateTimer.C
		}
	}
	defer func() {
		if lateTimer != nil {
			lateTimer.Stop()
		}
	}()
	armTimer()
	tick := time.NewTicker(r.f.opts.PollInterval)
	defer tick.Stop()
	var timeoutTimer *time.Timer
	defer func() {
		if timeoutTimer != nil {
			timeoutTimer.Stop()
		}
	}()
	onTaken := func() {
		if timeoutTimer != nil {
			return
		}
		r.markSent(it.resp.Messages)
		taken, takeC, doneC, timerC, s2sC = nil, nil, nil, nil, nil
		if !r.f.speculativeWT(it) {
			buffering()
		}
		timeoutTimer = time.NewTimer(r.wtTimeout())
		timeoutC = timeoutTimer.C
	}
	// A speculative task that a worker has becomes a normal one when an
	// input comes, which waits for the next task: a Temporal server writes
	// the task's events then.
	unspeculate := func() error {
		if !r.f.speculativeWT(it) {
			buffering()
			return nil
		}
		r.pokesTaken() // newInputs peeks at the inbox
		n, err := r.newInputs(false)
		if err != nil || n == 0 {
			return err
		}
		// The server writes the task's events now
		// (convertSpeculativeWorkflowTaskToNormal), its started event with
		// no worker's identity: readers of the task in flight see it so.
		started := proto.Clone(b.started).(*historypb.HistoryEvent)
		a := started.GetWorkflowTaskStartedEventAttributes()
		a.Identity, a.WorkerVersion = "", nil //nolint:staticcheck // as the server
		r.f.mu.Lock()
		it.speculative = false
		if it.started == b.started {
			// A copy: the response the worker got may share it.full.
			full := slices.Clone(it.full)
			full[len(full)-1] = started
			it.full, it.started = full, started
		}
		r.f.mu.Unlock()
		b.events[len(b.events)-1], b.started, b.stampLate = started, started, false
		buffering()
		return nil
	}
	if inline != nil {
		// The completion and this task's start are one write on a Temporal
		// server: the task takes no inputs that came since.
		err := r.checkRunning()
		if err == nil {
			err = r.takeTask(it, b, partial, takeRequest{identity: inline.identity, tq: b.sched.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue(), stamp: inline.stamp})
		}
		r.inline = inline // answered without the task if it did not start
		if err != nil {
			return wtResult{}, it, err
		}
		onTaken()
		if inline.answer == nil {
			r.f.mu.Lock()
			inline.reply.WorkflowTask = proto.Clone(it.resp).(*workflowservice.PollWorkflowTaskQueueResponse)
			r.f.mu.Unlock()
		}
		r.answerInline()
		if r.heldTransfers {
			// The last round's transfers come after the change that
			// started this task (workflowTask): their outcomes wait for the
			// next one, as what came while its worker has this one.
			r.heldTransfers = false
			out, err := r.transfers()
			if err != nil {
				return wtResult{}, it, err
			}
			r.held = append(r.held, out...)
		}
	}
	if eager != nil {
		// No input that came since the start goes into the task: on a
		// Temporal server it came after the task started.
		err := r.checkRunning()
		if err == nil {
			err = r.takeTask(it, b, partial, takeRequest{identity: eager.identity, tq: b.sched.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue()})
		}
		if err != nil {
			r.f.gaveEager(eager, nil)
			return wtResult{}, it, err
		}
		onTaken()
		r.answered()
		r.f.gaveEager(eager, it)
	}
	if r.k == 0 && takeC != nil {
		// What came between the run's start and its driver, whose pokes
		// this process did not see: a Temporal server wrote it after the
		// first task's scheduled event.
		if err := r.lateInputs(it, b, partial); err != nil {
			return wtResult{}, it, err
		}
	}
	for {
		// Once a worker has the task (and it is not speculative), what
		// comes waits for the next one, out of the history.
		r.rested(takeC == nil && wakeC == nil)
		select {
		case tr := <-takeC:
			// As on a Temporal server, no worker gets the task of a run
			// that closed, even before this driver saw it close.
			if err := r.checkRunning(); err != nil {
				return wtResult{}, it, err
			}
			// A worker polled the task: what came meanwhile goes in first.
			if err := r.lateInputs(it, b, partial); err != nil {
				return wtResult{}, it, err
			}
			if reason := r.startOverLimit(b); reason != "" {
				return wtResult{}, it, r.terminateUntaken(b, reason)
			}
			if err := r.takeTask(it, b, partial, tr); err != nil {
				return wtResult{}, it, err
			}
			r.answered()
			close(tr.done)
			onTaken()
		case <-taken:
			onTaken()
		case d := <-doneC:
			in, err := r.onDone(d)
			if err == nil && len(in) > 0 {
				err = r.checkLate(b, in)
			}
			if err == nil && len(in) > 0 {
				err = r.addLate(it, b, partial, in)
			}
			if err != nil {
				return wtResult{}, it, err
			}
		case <-timerC:
			if due := r.dueTimers(); len(due) > 0 {
				err := r.checkLate(b, due)
				if err == nil {
					err = r.addLate(it, b, partial, due)
				}
				if err != nil {
					return wtResult{}, it, err
				}
			}
			armTimer()
		case <-wakeC:
			// A terminate pokes too.
			err := r.checkRunning()
			if err == nil {
				if takeC != nil {
					err = r.lateInputs(it, b, partial)
				} else {
					err = unspeculate()
				}
			}
			if err != nil {
				return wtResult{}, it, err
			}
		case <-bufC:
			err := r.checkRunning()
			over := false
			if err == nil {
				over, err = overBuffer()
			}
			if err != nil {
				return wtResult{}, it, err
			}
			if over {
				return wtResult{forceClosed: true}, it, nil
			}
		case res := <-it.result:
			return res, it, nil
		case fr := <-freezeC:
			// A terminate: the task fails with FORCE_CLOSE_COMMAND if a
			// worker has it, and the inputs that came follow.
			task := r.forceClosedTask(b, takeC == nil, b.speculative && len(b.late) == 0)
			err := r.hold(fr, func(in []*historypb.HistoryEvent) []*historypb.HistoryEvent { return r.withInputs(task, in) })
			if err == nil && takeC != nil {
				err = r.lateInputs(it, b, partial) // it did not happen: the inputs it took go into the task
			}
			if err != nil {
				return wtResult{}, it, err
			}
			if tally != nil {
				tally = &bufferTally{after: r.inboxSeq} // the inputs it took are held (bufferFull counts them)
			}
		case <-timeoutC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				// A response claimed the task just now: take it.
				timeoutC = nil
				continue
			}
			return wtResult{timedOut: true}, it, nil // a late response finds nothing
		case <-deadlineC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				deadlineC = nil // a response claimed the task just now: take it
				continue
			}
			return wtResult{}, it, errRunTimedOut
		case <-s2sC:
			// No worker started the task in time. A poll that has it now
			// finds it gone (handOver).
			queue.remove(it)
			return wtResult{schedTimedOut: true}, it, nil
		case <-tick.C:
			if err := r.checkRunning(); err != nil {
				return wtResult{}, it, err
			}
			var err error
			over := false
			switch {
			case takeC != nil:
				err = r.lateInputs(it, b, partial)
				armTimer()
			case wakeC != nil:
				err = unspeculate()
			case tally != nil:
				over, err = overBuffer()
			}
			if err != nil {
				return wtResult{}, it, err
			}
			if over {
				return wtResult{forceClosed: true}, it, nil
			}
		case <-r.ctx.Done():
			return wtResult{}, it, fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
		}
	}
}

// taskEvents is the history a task hands out: on the sticky queue, the
// events after the started event of the last completed task.
func (r *run) taskEvents(full []*historypb.HistoryEvent, partial bool) []*historypb.HistoryEvent {
	if partial {
		for i, e := range full {
			if e.EventId > r.lastStarted {
				return full[i:]
			}
		}
	}
	return full
}

// lateInputs puts the inputs there are now into the task, which no worker
// has taken yet: updates admitted meanwhile go out with it too.
func (r *run) lateInputs(it *wtItem, b *wtBuild, partial bool) error {
	admitted := len(r.admitted)
	inputs, err := r.inputsNow()
	if err == nil {
		if err := r.checkLate(b, inputs); err != nil {
			return err
		}
	}
	if len(inputs) > 0 || len(r.admitted) != admitted {
		if lerr := r.addLate(it, b, partial, inputs); err == nil {
			err = lerr
		}
	}
	return err
}

// addLate adds inputs that came before a worker took the task (wtBuild).
func (r *run) addLate(it *wtItem, b *wtBuild, partial bool, inputs []*historypb.HistoryEvent) error {
	b.late = append(b.late, inputs...)
	r.layout(b)
	msgs, err := r.updateMessages(b.started.EventId, b.newOnly)
	if err != nil {
		return err
	}
	full := r.full(b)
	r.f.mu.Lock()
	it.full, it.started, it.speculative = full, b.started, b.speculative && len(b.late) == 0
	it.resp.StartedEventId, it.resp.Messages = b.started.EventId, msgs
	it.setHistory(r.taskEvents(full, partial))
	r.f.mu.Unlock()
	if len(inputs) > 0 {
		r.log.Info("inputs came before a worker took the task: it carries them", "inputs", len(inputs), "started", b.started.EventId)
	}
	return nil
}

// startSuggestion is whether task b's started event suggests
// continue-as-new, from the frontend's limits now: as on a Temporal server
// (AddWorkflowTaskStartedEvent), a limit that changed while the task
// waited for a worker applies to it.
func (r *run) startSuggestion(b *wtBuild) bool {
	return r.f.suggestContinueAsNew(b.suggestSize, b.suggestCount) || r.manyUpdates()
}

// takeTask hands the task to the worker that polled it. As a Temporal
// server does when the task starts (AddWorkflowTaskStartedEvent), a
// transient attempt that late inputs reached becomes a normal attempt 1
// whose scheduled event is written now, after them, and names the queue the
// worker polled; the task keeps its scheduled time.
func (r *run) takeTask(it *wtItem, b *wtBuild, partial bool, tr takeRequest) error {
	now := timestamppb.New(time.Now().UTC())
	if !b.afterLate || len(b.late) == 0 || r.wtAttempt == 1 {
		if s := b.sched.GetEventTime().AsTime(); !now.AsTime().After(s) {
			// Only a task whose scheduled event the start writes has its
			// time (atBatchEnd); the clock may not have moved since.
			now = timestamppb.New(s.Add(time.Microsecond))
		}
		b.stampLate = r.wtAttempt > 1 || (b.speculative && len(b.late) == 0)
		tr.suggest = r.startSuggestion(b)
		r.f.takeAt(it, tr, now)
		return nil
	}
	r.log.Info("inputs came while a retry waited: the worker gets attempt 1", "attempt", r.wtAttempt, "inputs", len(b.late))
	r.wtAttempt = 1
	r.shareTaskState()
	sched := proto.Clone(b.sched).(*historypb.HistoryEvent)
	sched.EventTime = now
	a := sched.GetWorkflowTaskScheduledEventAttributes()
	a.Attempt, a.TaskQueue = 1, tr.tq
	b.sched = sched
	r.layout(b)
	b.sched.TaskId = nextTaskID() // the start writes it, after the late inputs
	msgs, err := r.updateMessages(b.started.EventId, b.newOnly)
	if err != nil {
		return err
	}
	full := r.full(b)
	tr.suggest = r.startSuggestion(b)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	it.full, it.started = full, b.started
	it.resp.StartedEventId, it.resp.Messages, it.resp.Attempt = b.started.EventId, msgs, 1
	it.setHistory(r.taskEvents(full, partial))
	r.f.takeLocked(it, tr, now)
	return nil
}

// inputsNow takes the inputs there are now: activity outcomes, timers that
// are due, and the inbox's messages.
func (r *run) inputsNow() ([]*historypb.HistoryEvent, error) {
	r.pokesTaken() // drainInbox reads the inbox after this
	inputs := r.held
	r.held = nil
	// A Receive that completed while the run was suspended, or before the
	// process stopped, comes first: it arrived before anything seen now.
	for {
		if _, ok := r.ctx.GetCachedResult(receiveID(r.receives + 1)); !ok {
			break
		}
		msg, timedOut, err := r.receive()
		if err != nil {
			return inputs, err
		}
		if !timedOut {
			in, err := r.take(*msg)
			inputs = append(inputs, in...)
			if err != nil {
				return inputs, err
			}
		}
	}
	for more := true; more; {
		select {
		case d := <-r.done:
			in, err := r.onDone(d)
			if err != nil {
				return inputs, err
			}
			inputs = append(inputs, in...)
		default:
			more = false
		}
	}
	inputs = append(inputs, r.dueTimers()...)
	in, err := r.drainInbox()
	return append(inputs, in...), err
}

// nextTimer is when the first timer that has not fired fires.
func (r *run) nextTimer() (time.Time, bool) {
	var first time.Time
	found := false
	for _, t := range r.timers {
		if !t.fired && (!found || t.deadline.Before(first)) {
			first, found = t.deadline, true
		}
	}
	return first, found
}

// rewait waits for another response to a task whose response the server
// dropped (rearmWT took it back): the task stays started, as on a Temporal
// server, until it times out (startedAt plus the task timeout) or the run's
// deadline passes.
func (r *run) rewait(it *wtItem, startedAt time.Time, task func() []*historypb.HistoryEvent) (wtResult, error) {
	defer r.f.dropWT(it)
	var freezeC <-chan freezeReq
	if r.local != nil {
		freezeC = r.local.freeze
	}
	timeout := time.NewTimer(time.Until(startedAt.Add(r.wtTimeout())))
	defer timeout.Stop()
	timeoutC := timeout.C
	var deadlineC <-chan time.Time
	if !r.deadline.IsZero() {
		t := time.NewTimer(time.Until(r.deadline))
		defer t.Stop()
		deadlineC = t.C
	}
	tick := time.NewTicker(r.f.opts.PollInterval)
	defer tick.Stop()
	for {
		r.rested(true)
		select {
		case res := <-it.result:
			return res, nil
		case fr := <-freezeC:
			evs := task()
			if err := r.hold(fr, func(in []*historypb.HistoryEvent) []*historypb.HistoryEvent { return r.withInputs(evs, in) }); err != nil {
				return wtResult{}, err
			}
		case <-timeoutC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				timeoutC = nil // a response claimed the task just now: take it
				continue
			}
			return wtResult{timedOut: true}, nil
		case <-deadlineC:
			if r.f.claimWT(it.resp.TaskToken) == nil {
				deadlineC = nil // a response claimed the task just now: take it
				continue
			}
			return wtResult{}, errRunTimedOut
		case <-tick.C:
			if err := r.checkRunning(); err != nil {
				return wtResult{}, err
			}
		case <-r.ctx.Done():
			return wtResult{}, fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
		}
	}
}

// serverFailure is a Temporal server's failure from the server itself
// (failure.NewServerFailure): no source.
func serverFailure(message string, nonRetryable bool) *failurepb.Failure {
	return &failurepb.Failure{Message: message, FailureInfo: &failurepb.Failure_ServerFailureInfo{
		ServerFailureInfo: &failurepb.ServerFailureInfo{NonRetryable: nonRetryable},
	}}
}

// identityHistoryService is the identity a Temporal server gives what its
// history service does on its own, such as terminating a workflow.
const identityHistoryService = "history-service"

// commandEvents turns the worker's commands into events with IDs from
// nextID on. closing is set when a command closes the run.
func (r *run) commandEvents(c *workflowservice.RespondWorkflowTaskCompletedRequest, tm *taskMessages, completedID int64, now time.Time, nextID int64) (_ []*historypb.HistoryEvent, closing *closeSpec, _ error) {
	var out []*historypb.HistoryEvent
	var meta *sdkpb.UserMetadata
	add := func(attrs proto.Message) *historypb.HistoryEvent {
		e := newEvent(now, attrs)
		e.EventId = nextID
		e.UserMetadata = meta
		nextID++
		out = append(out, e)
		return e
	}
	type cancelCheck struct {
		a     *actState
		reqID int64
	}
	var cancels []cancelCheck
	if err := commandSequence(c.GetCommands()); err != nil {
		return nil, nil, err
	}
	lim, o := r.workflowLimits(), &r.f.opts
	cv := newCommandValidation(r)
	for _, cmd := range c.GetCommands() {
		meta = cmd.GetUserMetadata()
		switch cmd.GetCommandType() {
		case enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK:
			a := cmd.GetScheduleActivityTaskCommandAttributes()
			const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES
			// As the server's handleCommandScheduleActivity: validation
			// first, then the size and pending checks, then the mutable
			// state's add with its duplicate check.
			if err := validateCommandAttr(bad, validateActivityScheduleAttributes(a, r.attrs.GetWorkflowRunTimeout())); err != nil {
				return nil, nil, err
			}
			if err := lim.payload(protoSize(a.GetInput()), cmd.GetCommandType(), "ScheduleActivityTaskCommandAttributes.Input exceeds size limit.", bad); err != nil {
				return nil, nil, err
			}
			if err := lim.pending(&lim.activities, o.NumPendingActivitiesLimit, pendingActivitiesDescription,
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_PENDING_ACTIVITIES_LIMIT_EXCEEDED); err != nil {
				return nil, nil, err
			}
			if err := cv.checkDuplicateActivity(a.GetActivityId()); err != nil {
				return nil, nil, err
			}
			e := add(&historypb.ActivityTaskScheduledEventAttributes{
				ActivityId: a.GetActivityId(), ActivityType: a.GetActivityType(), TaskQueue: a.GetTaskQueue(),
				Header: a.GetHeader(), Input: a.GetInput(),
				ScheduleToCloseTimeout: a.GetScheduleToCloseTimeout(), ScheduleToStartTimeout: a.GetScheduleToStartTimeout(),
				StartToCloseTimeout: a.GetStartToCloseTimeout(), HeartbeatTimeout: a.GetHeartbeatTimeout(),
				WorkflowTaskCompletedEventId: completedID, RetryPolicy: a.GetRetryPolicy(),
				Priority: a.GetPriority(),
			})
			cv.noteActivity(a.GetActivityId(), e.EventId)
		case enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK:
			a := cmd.GetRequestCancelActivityTaskCommandAttributes()
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES, validateActivityCancelAttributes(a)); err != nil {
				return nil, nil, err
			}
			sched := a.GetScheduledEventId()
			if err := cv.checkActivityCancel(sched); err != nil {
				return nil, nil, err
			}
			e := add(&historypb.ActivityTaskCancelRequestedEventAttributes{ScheduledEventId: sched, WorkflowTaskCompletedEventId: completedID})
			cv.noteActivityCancel(sched)
			if act := r.acts[sched]; act != nil && !act.delivered {
				cancels = append(cancels, cancelCheck{a: act, reqID: e.EventId})
			}
		case enumspb.COMMAND_TYPE_START_TIMER:
			a := cmd.GetStartTimerCommandAttributes()
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_TIMER_ATTRIBUTES, validateTimerScheduleAttributes(a)); err != nil {
				return nil, nil, err
			}
			if err := cv.checkDuplicateTimer(a.GetTimerId()); err != nil {
				return nil, nil, err
			}
			e := add(&historypb.TimerStartedEventAttributes{
				TimerId: a.GetTimerId(), StartToFireTimeout: a.GetStartToFireTimeout(), WorkflowTaskCompletedEventId: completedID,
			})
			cv.noteTimerStarted(a.GetTimerId(), e.EventId)
		case enumspb.COMMAND_TYPE_CANCEL_TIMER:
			a := cmd.GetCancelTimerCommandAttributes()
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_TIMER_ATTRIBUTES, validateTimerCancelAttributes(a)); err != nil {
				return nil, nil, err
			}
			startedID, err := cv.cancelTimerTarget(a.GetTimerId())
			if err != nil {
				return nil, nil, err
			}
			add(&historypb.TimerCanceledEventAttributes{
				TimerId: a.GetTimerId(), StartedEventId: startedID, WorkflowTaskCompletedEventId: completedID, Identity: c.GetIdentity(),
			})
		case enumspb.COMMAND_TYPE_RECORD_MARKER:
			a := cmd.GetRecordMarkerCommandAttributes()
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_RECORD_MARKER_ATTRIBUTES, validateRecordMarkerAttributes(a)); err != nil {
				return nil, nil, err
			}
			if err := lim.payload(payloadsMapsSize(a.GetDetails()), cmd.GetCommandType(), "RecordMarkerCommandAttributes.Details exceeds size limit.",
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_RECORD_MARKER_ATTRIBUTES); err != nil {
				return nil, nil, err
			}
			add(&historypb.MarkerRecordedEventAttributes{
				MarkerName: a.GetMarkerName(), Details: a.GetDetails(), WorkflowTaskCompletedEventId: completedID,
				Header: a.GetHeader(), Failure: a.GetFailure(),
			})
		case enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES:
			a := cmd.GetUpsertWorkflowSearchAttributesCommandAttributes()
			if a != nil {
				if err := r.unaliasCommandSearchAttributes(&a.SearchAttributes); err != nil {
					return nil, nil, err
				}
			}
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES, r.validateUpsertWorkflowSearchAttributes(a)); err != nil {
				return nil, nil, err
			}
			if err := lim.upsert(a); err != nil {
				return nil, nil, err
			}
			add(&historypb.UpsertWorkflowSearchAttributesEventAttributes{
				WorkflowTaskCompletedEventId: completedID,
				SearchAttributes:             cmd.GetUpsertWorkflowSearchAttributesCommandAttributes().GetSearchAttributes(),
			})
		case enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES:
			a := cmd.GetModifyWorkflowPropertiesCommandAttributes()
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_MODIFY_WORKFLOW_PROPERTIES_ATTRIBUTES, validateModifyWorkflowProperties(a)); err != nil {
				return nil, nil, err
			}
			if err := lim.modify(a); err != nil {
				return nil, nil, err
			}
			add(&historypb.WorkflowPropertiesModifiedEventAttributes{
				WorkflowTaskCompletedEventId: completedID,
				UpsertedMemo:                 cmd.GetModifyWorkflowPropertiesCommandAttributes().GetUpsertedMemo(),
			})
		case enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION:
			a := cmd.GetStartChildWorkflowExecutionCommandAttributes()
			const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_START_CHILD_EXECUTION_ATTRIBUTES
			// As the server's handleCommandStartChildWorkflow: the
			// namespace lookup first, then the search attributes'
			// unaliasing, validation, the size and pending checks, then the
			// close/reuse policy defaults and the mutable state's add.
			if err := r.commandNamespace(a.GetNamespace()); err != nil { //nolint:staticcheck // the SDK still sends the namespace
				return nil, nil, err
			}
			if a != nil {
				if a.GetNamespace() == "" { //nolint:staticcheck // the SDK still sends the namespace
					a.Namespace = r.ns //nolint:staticcheck // the SDK still sends the namespace
				}
				if err := r.unaliasCommandSearchAttributes(&a.SearchAttributes); err != nil {
					return nil, nil, err
				}
			}
			if err := validateCommandAttr(bad, r.validateStartChildExecutionAttributes(a)); err != nil {
				return nil, nil, err
			}
			if a.GetInheritBuildId() && a.GetTaskQueue().GetName() != "" && a.GetTaskQueue().GetName() != r.queue { //nolint:staticcheck // the server still checks it
				return nil, nil, badCommandf(bad, "StartChildWorkflowExecution with UseCompatibleVersion cannot run on different task queue.")
			}
			if err := lim.payload(protoSize(a.GetInput()), cmd.GetCommandType(), "StartChildWorkflowExecutionCommandAttributes. Input exceeds size limit.", bad); err != nil {
				return nil, nil, err
			}
			if err := lim.memoSize(a.GetMemo(), cmd.GetCommandType(), "StartChildWorkflowExecutionCommandAttributes.Memo exceeds size limit.", bad); err != nil {
				return nil, nil, err
			}
			if err := lim.searchAttributeSizes(a.GetSearchAttributes(), bad); err != nil {
				return nil, nil, err
			}
			if err := lim.pending(&lim.children, o.NumPendingChildExecutionsLimit, pendingChildrenDescription,
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_PENDING_CHILD_WORKFLOWS_LIMIT_EXCEEDED); err != nil {
				return nil, nil, err
			}
			// The server's enums.SetDefaultParentClosePolicy and
			// enums.SetDefaultWorkflowIdReusePolicy.
			policy := a.GetParentClosePolicy()
			if policy == enumspb.PARENT_CLOSE_POLICY_UNSPECIFIED {
				policy = enumspb.PARENT_CLOSE_POLICY_TERMINATE
			}
			reuse := a.GetWorkflowIdReusePolicy()
			if reuse == enumspb.WORKFLOW_ID_REUSE_POLICY_UNSPECIFIED {
				reuse = enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
			}
			add(&historypb.StartChildWorkflowExecutionInitiatedEventAttributes{
				Namespace: r.ns, NamespaceId: namespaceID(r.ns), WorkflowId: a.GetWorkflowId(), WorkflowType: a.GetWorkflowType(),
				TaskQueue: a.GetTaskQueue(), Input: a.GetInput(), WorkflowExecutionTimeout: a.GetWorkflowExecutionTimeout(),
				WorkflowRunTimeout: a.GetWorkflowRunTimeout(), WorkflowTaskTimeout: a.GetWorkflowTaskTimeout(),
				ParentClosePolicy: policy, Control: a.GetControl(), WorkflowTaskCompletedEventId: completedID, //nolint:staticcheck // Control correlates the SDK's command
				WorkflowIdReusePolicy: reuse, RetryPolicy: a.GetRetryPolicy(), CronSchedule: a.GetCronSchedule(),
				Header: a.GetHeader(), Memo: a.GetMemo(), SearchAttributes: a.GetSearchAttributes(), Priority: a.GetPriority(),
			})
			cv.noteChild(a.GetWorkflowId())
		case enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION:
			a := cmd.GetSignalExternalWorkflowExecutionCommandAttributes()
			const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SIGNAL_WORKFLOW_EXECUTION_ATTRIBUTES
			if err := r.commandNamespace(a.GetNamespace()); err != nil { //nolint:staticcheck // the SDK still sends the namespace
				return nil, nil, err
			}
			if err := validateCommandAttr(bad, validateSignalExternalWorkflowExecutionAttributes(a)); err != nil {
				return nil, nil, err
			}
			if err := lim.pending(&lim.signals, o.NumPendingSignalsLimit, pendingSignalsDescription,
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_PENDING_SIGNALS_LIMIT_EXCEEDED); err != nil {
				return nil, nil, err
			}
			if err := lim.payload(protoSize(a.GetInput()), cmd.GetCommandType(), "SignalExternalWorkflowExecutionCommandAttributes.Input exceeds size limit.", bad); err != nil {
				return nil, nil, err
			}
			add(&historypb.SignalExternalWorkflowExecutionInitiatedEventAttributes{
				WorkflowTaskCompletedEventId: completedID, Namespace: r.ns, NamespaceId: namespaceID(r.ns),
				WorkflowExecution: a.GetExecution(), SignalName: a.GetSignalName(), Input: a.GetInput(),
				Control: a.GetControl(), ChildWorkflowOnly: a.GetChildWorkflowOnly(), Header: a.GetHeader(), //nolint:staticcheck // Control correlates the SDK's command
			})
		case enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION:
			a := cmd.GetRequestCancelExternalWorkflowExecutionCommandAttributes()
			const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_ATTRIBUTES
			if err := r.commandNamespace(a.GetNamespace()); err != nil { //nolint:staticcheck // the SDK still sends the namespace
				return nil, nil, err
			}
			if err := validateCommandAttr(bad, validateCancelExternalWorkflowExecutionAttributes(cv.childInitiated, a)); err != nil {
				return nil, nil, err
			}
			if err := lim.pending(&lim.cancels, o.NumPendingCancelRequestsLimit, pendingCancelsDescription,
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_PENDING_REQUEST_CANCEL_LIMIT_EXCEEDED); err != nil {
				return nil, nil, err
			}
			add(&historypb.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes{
				WorkflowTaskCompletedEventId: completedID, Namespace: r.ns, NamespaceId: namespaceID(r.ns),
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: a.GetWorkflowId(), RunId: a.GetRunId()},
				Control:           a.GetControl(), ChildWorkflowOnly: a.GetChildWorkflowOnly(), Reason: a.GetReason(), //nolint:staticcheck // Control correlates the SDK's command
			})
		case enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION:
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_COMPLETE_WORKFLOW_EXECUTION_ATTRIBUTES,
				validateCompleteWorkflowExecutionAttributes(cmd.GetCompleteWorkflowExecutionCommandAttributes())); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			result := cmd.GetCompleteWorkflowExecutionCommandAttributes().GetResult()
			// The server's cause, though no activity is scheduled.
			if err := lim.payload(protoSize(result), cmd.GetCommandType(), "CompleteWorkflowExecutionCommandAttributes.Result exceeds size limit.",
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SCHEDULE_ACTIVITY_ATTRIBUTES); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			next, _ := r.successor(closeCompleted, nil, result, now)
			add(&historypb.WorkflowExecutionCompletedEventAttributes{
				Result: result, WorkflowTaskCompletedEventId: completedID, NewExecutionRunId: nextRunID(next),
			})
			closing = &closeSpec{Status: statusCompleted, Next: next}
		case enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION:
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_FAIL_WORKFLOW_EXECUTION_ATTRIBUTES,
				validateFailWorkflowExecutionAttributes(cmd.GetFailWorkflowExecutionCommandAttributes())); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			failure := cmd.GetFailWorkflowExecutionCommandAttributes().GetFailure()
			if err := lim.payload(protoSize(failure), cmd.GetCommandType(), "FailWorkflowExecutionCommandAttributes.Failure exceeds size limit.",
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_FAIL_WORKFLOW_EXECUTION_ATTRIBUTES); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			next, state := r.successor(closeFailed, failure, nil, now)
			add(&historypb.WorkflowExecutionFailedEventAttributes{
				Failure: failure, RetryState: state, WorkflowTaskCompletedEventId: completedID, NewExecutionRunId: nextRunID(next),
			})
			closing = &closeSpec{Status: statusFailed, Next: next}
		case enumspb.COMMAND_TYPE_CANCEL_WORKFLOW_EXECUTION:
			if err := validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_WORKFLOW_EXECUTION_ATTRIBUTES,
				validateCancelWorkflowExecutionAttributes(cmd.GetCancelWorkflowExecutionCommandAttributes())); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			add(&historypb.WorkflowExecutionCanceledEventAttributes{
				WorkflowTaskCompletedEventId: completedID, Details: cmd.GetCancelWorkflowExecutionCommandAttributes().GetDetails(),
			})
			closing = &closeSpec{Status: statusCanceled}
		case enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION:
			a := cmd.GetContinueAsNewWorkflowExecutionCommandAttributes()
			const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CONTINUE_AS_NEW_ATTRIBUTES
			if a != nil {
				if err := r.unaliasCommandSearchAttributes(&a.SearchAttributes); err != nil {
					return nil, nil, r.closeRefused(err)
				}
			}
			if err := validateCommandAttr(bad, r.validateContinueAsNewWorkflowExecutionAttributes(a)); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			if a.GetInheritBuildId() && a.GetTaskQueue().GetName() != "" && a.GetTaskQueue().GetName() != r.queue { //nolint:staticcheck // the server still checks it
				return nil, nil, r.closeRefused(badCommandf(bad, "ContinueAsNew with UseCompatibleVersion cannot run on different task queue."))
			}
			if err := lim.payload(protoSize(a.GetInput()), cmd.GetCommandType(), "ContinueAsNewWorkflowExecutionCommandAttributes. Input exceeds size limit.", bad); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			if err := lim.memoSize(a.GetMemo(), cmd.GetCommandType(), "ContinueAsNewWorkflowExecutionCommandAttributes. Memo exceeds size limit.", bad); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			if err := lim.searchAttributeSizes(a.GetSearchAttributes(), bad); err != nil {
				return nil, nil, r.closeRefused(err)
			}
			next, attrs := r.continueAsNew(a, now)
			add(&historypb.WorkflowExecutionContinuedAsNewEventAttributes{
				NewExecutionRunId: next.RunID, WorkflowType: attrs.GetWorkflowType(), TaskQueue: attrs.GetTaskQueue(),
				Input: attrs.GetInput(), WorkflowRunTimeout: attrs.GetWorkflowRunTimeout(), WorkflowTaskTimeout: attrs.GetWorkflowTaskTimeout(),
				WorkflowTaskCompletedEventId: completedID, BackoffStartInterval: a.GetBackoffStartInterval(),
				Initiator: attrs.GetInitiator(), LastCompletionResult: a.GetLastCompletionResult(),
				Header: attrs.GetHeader(), Memo: a.GetMemo(), SearchAttributes: a.GetSearchAttributes(),
			})
			closing = &closeSpec{Status: statusContinuedAsNew, Next: next}
		case enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE:
			a := cmd.GetProtocolMessageCommandAttributes()
			if err := validateCommandAttr(badUpdateMessage, validateProtocolMessageAttributes(a)); err != nil {
				return nil, nil, err
			}
			if err := tm.command(a.GetMessageId(), add); err != nil {
				return nil, nil, err
			}
		default:
			return nil, nil, fmt.Errorf("command %s is not supported", cmd.GetCommandType())
		}
	}
	meta = nil
	if err := tm.rest(closing != nil, c.GetForceCreateNewWorkflowTask(), add); err != nil {
		return nil, nil, err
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

// unhandledRound is the round recorded instead of a closing one when a
// message waits in the inbox (roundInput.Unhandled): its events, and what
// the task the server fails then does to updates (taskFailedUpdates).
type unhandledRound struct {
	events []*historypb.HistoryEvent
	u      *roundUpdates
}

// roundHistoryTotals is the size and length of the history after events,
// from the size and next event ID before them.
func roundHistoryTotals(before, nextID int64, events []*historypb.HistoryEvent) (size, count int64) {
	size, count = before, nextID-1
	for _, e := range events {
		size += eventBytes(e)
		count = e.GetEventId()
	}
	return size, count
}

// record writes round k+1 and applies it. A round that closes the run
// passes how (cl) and the round recorded instead if a message waits in the
// inbox (alt); closed reports which one was recorded. u is what the task
// did to updates, or what its failure does to them.
func (r *run) record(events []*historypb.HistoryEvent, sticky string, cl *closeSpec, alt *unhandledRound, u *roundUpdates) (closed bool, err error) {
	k := r.k + 1
	var unhandled []*historypb.HistoryEvent
	if alt != nil {
		unhandled = alt.events
	}
	events, unhandled = withTaskIDs(events), withTaskIDs(unhandled)
	roundSize, roundCount := roundHistoryTotals(r.histBytes, r.nextID, events)
	unhandledSize, unhandledCount := roundHistoryTotals(r.histBytes, r.nextID, unhandled)
	unstuck, stickyTimeout, attempt, quiet := r.taskUnstuck, r.stickyTimeout, r.roundAttempt, r.quietRound
	r.taskUnstuck, r.stickyTimeout, r.roundAttempt, r.quietRound = false, 0, 0, false
	if sticky == "" {
		stickyTimeout = 0
	}
	in := roundInput{
		Round: Round{K: k, Receives: r.sinceRound, History: encodeEvents(events),
			HistorySize: roundSize, HistoryCount: roundCount,
			Sticky: sticky, StickyTimeout: stickyTimeout, Unstuck: unstuck, Inbox: r.inboxSeq, Attempt: attempt, Quiet: quiet},
		Namespace: r.ns, WorkflowID: r.wfID, RunID: r.runID,
	}
	if u != nil {
		in.Round.Rejected, in.Updates = u.rejected, u.changes
	}
	if cl != nil {
		last := events[len(events)-1]
		cl.At, cl.HistoryLength = last.GetEventTime().AsTime(), last.GetEventId()
		cl.Parent = parentOf(r.attrs)
		in.Close = cl
		if unhandled != nil {
			in.Unhandled = &Round{K: k, Receives: r.sinceRound, History: encodeEvents(unhandled),
				HistorySize: unhandledSize, HistoryCount: unhandledCount,
				Unhandled: true, Unstuck: unstuck, Inbox: r.inboxSeq}
			if alt.u != nil {
				in.UnhandledUpdates = alt.u.changes
			}
		}
	}
	if in.Unhandled != nil && r.f.beforeCloseRound != nil {
		r.f.beforeCloseRound(r.wfID)
	}
	got, err := r.f.roundAct.Execute(r.ctx, in, romancy.WithActivityID(roundID(k)))
	if err != nil {
		return false, err
	}
	closed = cl != nil
	if got.Unhandled {
		r.log.Info("a message reached the inbox while the task closed the workflow: UNHANDLED_COMMAND")
		events, sticky, stickyTimeout, closed, u = unhandled, "", 0, false, alt.u
	}
	r.k, r.sinceRound, r.carry, r.lastSticky, r.lastStickyTimeout, r.bufferedUpTo = k, 0, nil, sticky, stickyTimeout, got.Buffered
	clear(r.quiet) // what the run took is in the round now
	clear(r.changes)
	r.afterRound = !closed && !quiet
	r.apply(events, unstuck)
	if attempt > 0 {
		r.wtAttempt = attempt
		r.shareTaskState()
	}
	if u != nil {
		r.rejectUpdates(u.rejected)
		r.rejectUpdates(u.aborted)
	}
	if closed {
		r.restedFinal() // a history read finds the close event from now on
	}
	if closed || (u != nil && len(u.changes) > 0) {
		r.answered()
		r.f.upd.notify() // update RPCs waiting in this process look again
	}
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
	rr, err := readRecord[runRecord](r.ctx.Context(), r.s, runPath(r.ns, r.runID))
	if err != nil {
		return fmt.Errorf("read run record: %v: %w", err, romancy.ErrRunAborted)
	}
	if rr != nil && rr.Status == statusTerminated {
		return errTerminated
	}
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
	r.restedFinal()
	if err := r.closeSteps(); err != nil {
		return Output{}, err
	}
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
	case *historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes:
		// The server terminated the workflow: a command over a size limit.
		if err := r.s.CancelInstance(r.ctx.Context(), r.runID, "temporal: terminated"); err != nil && !errors.Is(err, storage.ErrWorkflowNotCancellable) {
			return Output{}, fmt.Errorf("mark cancelled: %v: %w", err, romancy.ErrRunAborted)
		}
		r.log.Info("run terminated by the server: instance marked cancelled", "reason", a.WorkflowExecutionTerminatedEventAttributes.GetReason())
		return Output{Status: statusTerminated}, nil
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
		msg, _, err := r.receive()
		if err != nil {
			return err
		}
		if msg != nil && msg.Kind == "update" {
			// The round's events and rejections say what became of it.
			if err := r.takeUpdate(*msg); err != nil {
				return err
			}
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
	m.seq = msg.ID
	return &m, false, nil
}

// collect gathers the inputs of the next round. With needInput it returns
// once there is at least one; with until it returns at that time. While
// activities run it waits in the process; otherwise it calls Receive on the
// inbox with the earliest deadline as the timeout, and the run suspends
// until a message or the timeout.
func (r *run) collect(until time.Time, needInput bool) ([]*historypb.HistoryEvent, error) {
	r.effects()
	// What is there at the first look after a round came while its task
	// ran: the round's change flushed it (checkIdle checks it not), and
	// scheduled the next task when one is due. The round's commands that
	// reach other executions come after that change, as a Temporal
	// server's transfer queue carries them out after it: once the task is
	// scheduled when the change scheduled one (lateTransfers), else before
	// the run waits.
	flushed := r.afterRound
	r.afterRound = false
	var inputs []*historypb.HistoryEvent
	transfers := flushed
	if !flushed {
		out, err := r.transfers()
		if err != nil {
			return nil, err
		}
		inputs = out
	}
	due := func() {
		if transfers {
			r.lateTransfers, transfers = true, false
		}
	}
	for {
		// What is there now.
		from := len(inputs)
		in, err := r.inputsNow()
		inputs = append(inputs, in...)
		if err != nil {
			return inputs, err
		}
		if !flushed {
			if err := r.checkIdle(inputs, from); err != nil {
				return inputs, err
			}
		}
		flushed = false
		if !r.deadline.IsZero() && !time.Now().Before(r.deadline) {
			return inputs, errRunTimedOut
		}
		if needInput && len(inputs) > 0 && len(r.admitted) == 0 && !r.needsTask(r.carry) && !r.needsTask(inputs) {
			// Options updates alone: the run waits on with them written.
			if err := r.recordQuiet(inputs); err != nil {
				return nil, err
			}
			inputs = nil
		}
		if (needInput && (len(inputs) > 0 || len(r.admitted) > 0)) || (r.inBackoff && r.skipDelay) {
			due()
			return inputs, nil
		}
		if !until.IsZero() && !time.Now().Before(until) {
			due()
			return inputs, nil
		}
		// Wait: in the process while activities run or a deadline is near,
		// else suspended on the inbox.
		deadline, has := r.nextDeadline()
		if !until.IsZero() && (!has || until.Before(deadline)) {
			deadline, has = until, true
		}
		idle := len(inputs) == 0 && len(r.carry) == 0 && len(r.admitted) == 0 && needInput
		// The completion that asked for the next task returns without one
		// (inline): none is due now.
		r.answerInline()
		if transfers {
			// The change scheduled no task: the outcomes come now, and the
			// task they need after them.
			transfers = false
			from := len(inputs)
			out, err := r.transfers()
			if err != nil {
				return inputs, err
			}
			if len(out) > 0 {
				inputs = append(inputs, out...)
				if err := r.checkIdle(inputs, from); err != nil {
					return inputs, err
				}
				continue
			}
		}
		if len(r.live) > 0 || (has && time.Until(deadline) <= r.f.opts.WaitInProcess) {
			r.restIdle(idle)
			d, err := r.waitInProcess(until, inputs)
			r.local.idle.Store(false)
			if err != nil {
				return nil, err
			}
			if d != nil {
				in, err := r.onDone(*d)
				if err != nil {
					return nil, err
				}
				from := len(inputs)
				inputs = append(inputs, in...)
				if err := r.checkIdle(inputs, from); err != nil {
					return inputs, err
				}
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
		r.restIdle(idle)
		msg, timedOut, err := r.receive(opts...)
		r.local.idle.Store(false)
		if err != nil {
			return nil, err
		}
		if !timedOut {
			in, err := r.take(*msg)
			if err != nil {
				return inputs, err
			}
			from := len(inputs)
			inputs = append(inputs, in...)
			if err := r.checkIdle(inputs, from); err != nil {
				return inputs, err
			}
		}
	}
}

// restIdle publishes whether the run waits for inputs with none taken
// (localRun.idle). A run that waits so has no workflow task in flight or
// due: the queries its registry holds are unblocked, as after a completion
// that leaves no task due (Frontend.answerQueries), under the f.mu that a
// query's choice holds (Frontend.bufferQuery).
func (r *run) restIdle(idle bool) {
	if !idle {
		r.local.idle.Store(false)
		return
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	r.local.idle.Store(true)
	r.f.endQueriesLocked(r.runID, queryUnblocked, nil)
}

// waitInProcess waits, with activities running, for an outcome, a timer, the
// end of until, the next poll of the inbox and the status, or a terminate,
// which writes the inputs collect gathered (pending).
func (r *run) waitInProcess(until time.Time, pending []*historypb.HistoryEvent) (*actDone, error) {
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
	r.rested(false)
	select {
	case d := <-r.done:
		return &d, nil
	case fr := <-r.local.freeze:
		return nil, r.hold(fr, func(in []*historypb.HistoryEvent) []*historypb.HistoryEvent {
			return r.idleRound(append(slices.Clone(pending), in...))
		})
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
	var inputs []*historypb.HistoryEvent
	for {
		// The storage hands the pending messages out a page at a time; as
		// on a Temporal server, what waits is all taken at once.
		pending, err := r.s.GetPendingChannelMessagesForInstance(r.ctx.Context(), r.runID, inboxChannel(r.runID))
		if err != nil {
			return inputs, fmt.Errorf("peek inbox: %v: %w", err, romancy.ErrRunAborted)
		}
		if len(pending) == 0 {
			return inputs, nil
		}
		for range pending {
			msg, timedOut, err := r.receive()
			if err != nil {
				return inputs, err
			}
			if !timedOut {
				in, err := r.take(*msg)
				if err != nil {
					return inputs, err
				}
				inputs = append(inputs, in...)
			}
		}
	}
}

// take turns an inbox message into the run's inputs. A "terminated"
// message ends the wait with errTerminated.
func (r *run) take(m InboxMessage) ([]*historypb.HistoryEvent, error) {
	r.skipDelay = r.skipDelay || m.SkipDelay
	switch m.Kind {
	case "terminated":
		return nil, errTerminated
	case "update":
		return nil, r.takeUpdate(m) // no event: the next task delivers it as a message
	}
	if m.Kind == "child" || m.External != nil {
		// A child's close, and a signal or cancel request another workflow
		// or a parent close policy sent: no request checked them.
		return r.madeHere(r.inboxEvent(m)), nil
	}
	return r.inboxEvent(m), nil
}

// inboxEvent is the event of an inbox message; a second cancel request has
// none, nor has the close of a child the run does not wait for.
func (r *run) inboxEvent(m InboxMessage) []*historypb.HistoryEvent {
	switch m.Kind {
	case "cancel":
		if r.cancelRequested {
			return nil
		}
		r.cancelRequested = true
		return []*historypb.HistoryEvent{cancelRequestedEvent(m)}
	case "child":
		return r.childEvent(m)
	case "options":
		ev := optionsUpdatedEvent(m)
		if r.inboxSeq > r.bufferedUpTo {
			r.quiet[ev] = true // it came while the run had no workflow task
		}
		return []*historypb.HistoryEvent{ev}
	}
	return []*historypb.HistoryEvent{signalEvent(m)}
}

// optionsUpdatedEvent is the event of an options update (inboxEvent): the
// WorkflowExecutionOptionsUpdated that a start which used the open run
// with OnConflictOptions sent (startIn), at the time the run takes it, as
// its signals.
func optionsUpdatedEvent(m InboxMessage) *historypb.HistoryEvent {
	ev := &historypb.HistoryEvent{}
	if err := decodeInto(m.Event, ev); err != nil || ev.GetWorkflowExecutionOptionsUpdatedEventAttributes() == nil {
		ev = newEvent(time.Now(), &historypb.WorkflowExecutionOptionsUpdatedEventAttributes{})
		ev.WorkerMayIgnore = true
	}
	ev.EventTime = timestamppb.New(time.Now().UTC())
	return ev
}

// needsTask reports whether inputs need a workflow task: all but the
// options updates that came while the run had none (run.quiet), which a
// Temporal server writes as they come, with no task
// (UpdateWorkflowWithoutWorkflowTask).
func (r *run) needsTask(inputs []*historypb.HistoryEvent) bool {
	return slices.ContainsFunc(inputs, func(e *historypb.HistoryEvent) bool { return !r.quiet[e] })
}

// recordQuiet records options updates that came while the run had no
// workflow task, which need none (needsTask), as a round of their events
// alone: the run stays as sticky as it was.
func (r *run) recordQuiet(inputs []*historypb.HistoryEvent) error {
	r.stickyTimeout, r.quietRound = r.lastStickyTimeout, true
	_, err := r.record(r.numbered(inputs, r.nextID), r.lastSticky, nil, nil, nil)
	return err
}

// signalEvent is the event of a signal (inboxEvent).
func signalEvent(m InboxMessage) *historypb.HistoryEvent {
	header := &commonpb.Header{}
	if len(m.Header) == 0 || decodeInto(m.Header, header) != nil {
		header = nil
	}
	e := newEvent(time.Now(), &historypb.WorkflowExecutionSignaledEventAttributes{
		SignalName: m.Name, Input: payloads(m.Input), Identity: m.Identity, Header: header,
		ExternalWorkflowExecution: m.External.proto(),
	})
	e.Links = decodeLinks(m.Links)
	return e
}

// cancelRequestedEvent is the event of a first cancel request (inboxEvent).
func cancelRequestedEvent(m InboxMessage) *historypb.HistoryEvent {
	e := newEvent(time.Now(), &historypb.WorkflowExecutionCancelRequestedEventAttributes{
		Cause: m.Reason, Identity: m.Identity, ExternalInitiatedEventId: m.ExternalInitiated, ExternalWorkflowExecution: m.External.proto(),
	})
	e.Links = decodeLinks(m.Links)
	return e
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

// timerEnded takes the timer that TimerStarted startedID started off the
// run's timers: a fire that waited in run.held (bufferFull) for a timer
// whose ID a later TimerStarted took again ends the old timer only. A
// cancel removes the timer's fire that waits there, as the server's
// AddTimerCanceledEvent removes a buffered TimerFired.
func (r *run) timerEnded(id string, startedID int64, canceled bool) {
	if t := r.timers[id]; t != nil && (startedID == 0 || t.startedID == startedID) {
		delete(r.timers, id)
	}
	if canceled {
		r.held = slices.DeleteFunc(r.held, func(e *historypb.HistoryEvent) bool {
			f := e.GetTimerFiredEventAttributes()
			return f != nil && f.GetTimerId() == id && f.GetStartedEventId() == startedID
		})
	}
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
	// One change: the server's timer task fires every timer that is due.
	return r.madeHere(out)
}

// madeHere marks events as one change the driver made by itself (a timer
// that fired, an activity attempt that timed out, a child's close, a
// signal or cancel request from another workflow or a parent close
// policy), which the server checks against the history limits as it makes
// it (checkMade): the changes requests make were checked by their requests.
func (r *run) madeHere(events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	if len(events) > 0 {
		r.lastChange++
		for _, e := range events {
			r.changes[e] = r.lastChange
		}
	}
	return events
}

// onDone takes the outcome of an activity's goroutine.
func (r *run) onDone(d actDone) ([]*historypb.HistoryEvent, error) {
	d.a.running = false
	delete(r.live, d.a)
	if d.fin.counted {
		r.outcomesSeen++
	}
	if d.err != nil {
		return nil, d.err
	}
	if r.acts[d.a.sched] != d.a || d.fin.kind == "" {
		return nil, nil // closed already (canceled before it started) or abandoned
	}
	d.a.delivered = true
	if d.fin.kind == "timed_out" {
		return r.madeHere(r.activityEvents(d.a, d.fin)), nil // the server's timer task
	}
	return r.activityEvents(d.a, d.fin), nil
}
