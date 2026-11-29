package temporalcompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/temporalcompat/internal/schedule"
	"github.com/i2y/romancy/temporalcompat/internal/visibility"
)

// Schedules.
//
// A schedule is a record in romancy's actor FS (schedRecord) and a romancy
// instance, the schedule workflow, that carries out its actions. The record
// holds what a Temporal server's scheduler workflow keeps
// (schedule.Scheduler). The RPCs change it under its row lock and wake the
// instance. The instance runs a step at each wakeup the state asks for and
// on each inbox message: in one transaction it takes the lock, notes the
// tracked workflows that closed, buffers the action times that came, and
// starts, cancels or terminates workflows. Describe and List read the
// record. This is the server's design with the scheduler workflow's signals
// and queries replaced by the record.
//
// Lock order: a schedule's record, then the workflow ID records its step
// touches. A run never takes a schedule's record. A chain the schedule
// started names the schedule's instance (wfRecord.Schedule), and the
// transaction that ends the chain only puts a message in that instance's
// inbox; the step reads the outcome from the chain itself.
//
// Timing: romancy notices an expired Receive only every few seconds (its
// message check interval). So the process that ran a step also arms a
// timer that wakes the instance at the next action time with an inbox
// message, and the Receive's own timeout, a second later, is the fallback
// when that process is gone.

const scheduleWorkflowName = "temporalcompat/schedule"

const (
	// schedulerWorkflowIDPrefix prefixes the workflow ID of a server's
	// scheduler workflow, which its errors name.
	schedulerWorkflowIDPrefix = "temporal-sys-scheduler:"
	// The schedule workflow recurs (romancy.Recur, which keeps its
	// instance) after scheduleRecurAfter steps when the next wakeup is at
	// least scheduleRecurQuiet away, and after scheduleRecurMax steps in
	// any case (Frontend.schedRecurAfter, schedRecurMax).
	scheduleRecurAfter = 50
	scheduleRecurMax   = 500
	scheduleRecurQuiet = 10 * time.Second
	// scheduleFallback is how much later than the timer the Receive of a
	// waiting schedule times out.
	scheduleFallback = time.Second
	// scheduleRequestMemory is how many PatchSchedule and UpdateSchedule
	// request IDs a schedule remembers, to apply a repeated request once.
	scheduleRequestMemory = 100
)

// schedRecord is the record of a schedule.
type schedRecord struct {
	Namespace  string `json:"namespace"`
	ScheduleID string `json:"schedule_id"`
	InstanceID string `json:"instance_id"` // the schedule workflow's instance
	RequestID  string `json:"request_id,omitempty"`
	// Requests are the request IDs of the last patches and updates applied
	// (at most scheduleRequestMemory).
	Requests         []string            `json:"requests,omitempty"`
	Memo             json.RawMessage     `json:"memo,omitempty"`              // protojson Memo
	SearchAttributes json.RawMessage     `json:"search_attributes,omitempty"` // protojson SearchAttributes
	State            *schedule.Scheduler `json:"state"`
}

func schedPrefix(ns string) string { return "/temporal/" + nsKey(ns) + "/sched/" }

func schedPath(ns, id string) string {
	h := sha256.Sum256([]byte(id))
	return schedPrefix(ns) + hex.EncodeToString(h[:])
}

func errScheduleNotFound() error { return serviceerror.NewNotFound("schedule not found") }

// scheduleNow is the time a schedule step or change goes by (shifted by
// schedSkew in tests).
func (f *Frontend) scheduleNow() time.Time {
	return time.Now().UTC().Add(time.Duration(f.schedSkew.Load()))
}

// seen reports whether a patch or update with requestID was applied
// already, and remembers it otherwise. A server applies a repeated one once
// too: it reaches the scheduler workflow as a signal with the request ID.
func (rec *schedRecord) seen(requestID string) bool {
	if requestID == "" {
		return false
	}
	if slices.Contains(rec.Requests, requestID) {
		return true
	}
	rec.Requests = append(rec.Requests, requestID)
	if n := len(rec.Requests); n > scheduleRequestMemory {
		rec.Requests = slices.Clone(rec.Requests[n-scheduleRequestMemory:])
	}
	return false
}

// attributes are the schedule's memo and search attributes (nil when it
// has none).
func (rec *schedRecord) attributes() (*commonpb.Memo, *commonpb.SearchAttributes, error) {
	var memo *commonpb.Memo
	var sa *commonpb.SearchAttributes
	if len(rec.Memo) > 0 {
		memo = &commonpb.Memo{}
		if err := decodeInto(rec.Memo, memo); err != nil {
			return nil, nil, err
		}
	}
	if len(rec.SearchAttributes) > 0 {
		sa = &commonpb.SearchAttributes{}
		if err := decodeInto(rec.SearchAttributes, sa); err != nil {
			return nil, nil, err
		}
	}
	return memo, sa, nil
}

// --- the schedule workflow ------------------------------------------------------

type schedIn struct {
	Namespace  string `json:"namespace"`
	ScheduleID string `json:"schedule_id"`
}

type schedStepIn struct {
	Namespace  string `json:"namespace"`
	ScheduleID string `json:"schedule_id"`
	InstanceID string `json:"instance_id"`
}

type schedStepOut struct {
	// Done is set when the schedule is gone: deleted, or deleted and
	// created again (with another instance).
	Done bool      `json:"done,omitempty"`
	Now  time.Time `json:"now"`
	// Wake is the next wakeup; zero is none (paused, no actions left, no
	// action times ahead): only a message wakes the instance.
	Wake time.Time `json:"wake"`
}

func scheduleStepID(k int) string { return fmt.Sprintf("schedule_step:%d", k) }

// runSchedule is the schedule workflow.
func (f *Frontend) runSchedule(ctx *romancy.WorkflowContext, in schedIn) (struct{}, error) {
	err := f.scheduleLoop(ctx, in)
	if sig := replay.AsSuspendSignal(err); sig != nil {
		if sig.Type == replay.SuspendForRecur {
			f.resumeRecurred(ctx.InstanceID())
		} else {
			f.recheckSuspended(ctx.InstanceID())
		}
	}
	return struct{}{}, err
}

// resumeRecurred resumes a schedule instance as soon as its recur has
// committed. romancy's recur check, which would resume it, runs only every
// few seconds (WithRecurCheckInterval), and a schedule's next action may be
// due before that. This does what the check does: it takes the lock of the
// recurred instance, sets it running and wakes the resumption loop. Should
// the check get there first, the lock or the status stops this.
func (f *Frontend) resumeRecurred(instanceID string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st := f.app.Storage()
		for range 100 {
			time.Sleep(20 * time.Millisecond)
			inst, err := st.GetInstance(ctx, instanceID)
			if err != nil || inst == nil {
				return
			}
			if inst.Status != storage.StatusRecurred {
				// Running: the recur has not committed yet, or the check
				// resumed it. Anything else: it has ended.
				if inst.Status != storage.StatusRunning {
					return
				}
				continue
			}
			lockID := storage.NewLockIdentity("temporalcompat-schedule")
			ok, err := st.TryAcquireLock(ctx, instanceID, lockID, replay.LockLeaseSeconds)
			if err != nil {
				return
			}
			if !ok {
				continue
			}
			err = st.UpdateInstanceStatusIfLocked(ctx, instanceID, storage.StatusRunning, "", lockID)
			_ = st.ReleaseLock(ctx, instanceID, lockID)
			if err == nil {
				f.app.WakeResumption()
			}
			return
		}
	}()
}

// scheduleLoop runs a step, then waits on the inbox until the next wakeup
// or a message, and again. Every decision depends only on what the steps
// recorded, so a replay takes the same path.
func (f *Frontend) scheduleLoop(ctx *romancy.WorkflowContext, in schedIn) error {
	if err := romancy.Subscribe(ctx, Inbox, romancy.ModeDirect); err != nil {
		return err
	}
	step := schedStepIn{Namespace: in.Namespace, ScheduleID: in.ScheduleID, InstanceID: ctx.InstanceID()}
	for k := 1; ; k++ {
		out, err := f.schedStepAct.Execute(ctx, step, romancy.WithActivityID(scheduleStepID(k)))
		if err != nil {
			return err
		}
		if out.Done {
			return nil
		}
		quiet := out.Wake.IsZero() || out.Wake.Sub(out.Now) >= scheduleRecurQuiet
		if k >= int(f.schedRecurMax.Load()) || (k >= int(f.schedRecurAfter.Load()) && quiet) {
			_, err := romancy.Recur(ctx, in)
			return err
		}
		var opts []romancy.ReceiveOption
		if !out.Wake.IsZero() {
			opts = append(opts, romancy.WithReceiveTimeout(max(out.Wake.Sub(out.Now), 0)+scheduleFallback))
		}
		if _, err := romancy.Receive[InboxMessage](ctx, Inbox, opts...); err != nil {
			var te *romancy.ChannelMessageTimeoutError
			if !errors.As(err, &te) {
				return err
			}
		}
	}
}

// scheduleStep is the body of a schedule workflow's step
// (Frontend.schedStepAct): one turn of a server's scheduler loop, in a
// transaction of its own. A terminate of a run whose driver is here holds
// the driver still (withFrozen), as a terminate request does: the
// transaction asks for it with a holdFirstError, and is tried again with
// the run held. A replay of a step whose result was not recorded does
// what is due then.
func (f *Frontend) scheduleStep(ctx context.Context, in schedStepIn) (schedStepOut, error) {
	var out schedStepOut
	held := ""
	for {
		err := f.withFrozen(ctx, held, func(ctx context.Context) error {
			return f.inTx(ctx, func(tx context.Context) (err error) {
				if held != "" {
					tx = context.WithValue(tx, holdAskedKey{}, true)
				}
				out, err = f.scheduleStepIn(tx, in)
				return err
			})
		})
		var hf *holdFirstError
		if held == "" && errors.As(err, &hf) {
			held = hf.runID
			continue
		}
		return out, abortOn("schedule step", err)
	}
}

// scheduleStepIn is scheduleStep's transaction.
func (f *Frontend) scheduleStepIn(tx context.Context, in schedStepIn) (schedStepOut, error) {
	st := f.app.Storage()
	path := schedPath(in.Namespace, in.ScheduleID)
	rec, version, err := lockRecord[schedRecord](tx, st, path)
	if err != nil {
		return schedStepOut{}, err
	}
	now := f.scheduleNow()
	if rec == nil || rec.InstanceID != in.InstanceID {
		return schedStepOut{Done: true, Now: now}, nil
	}
	s := rec.State
	if err := f.refreshSchedule(tx, s); err != nil {
		return schedStepOut{}, err
	}
	next := s.Advance(now)
	s.ProcessBackfills()
	if err := f.scheduleActions(tx, rec, now); err != nil {
		return schedStepOut{}, err
	}
	if exp := s.RetentionExpiration(next); !exp.IsZero() && !exp.After(now) {
		// Nothing more to do since its retention began: the schedule ends,
		// as a server's scheduler workflow does.
		if err := st.FSDelete(tx, path, version); err != nil {
			return schedStepOut{}, err
		}
		afterCommit(tx, st, func(context.Context) {
			f.armScheduleTimer(in.InstanceID, time.Time{})
			f.log.Info("schedule ended by retention", "schedule", in.ScheduleID, "instance", in.InstanceID)
		})
		return schedStepOut{Done: true, Now: now}, nil
	}
	if err := writeRecord(tx, st, path, rec, version); err != nil {
		return schedStepOut{}, err
	}
	wake := s.NextWakeup(now, next)
	afterCommit(tx, st, func(context.Context) { f.armScheduleTimer(in.InstanceID, wake) })
	return schedStepOut{Now: now, Wake: wake}, nil
}

// refreshSchedule reports the tracked chains that ended (Closed).
func (f *Frontend) refreshSchedule(ctx context.Context, s *schedule.Scheduler) error {
	for _, exec := range slices.Clone(s.Info.GetRunningWorkflows()) {
		end, err := f.chainEnd(ctx, exec.GetWorkflowId(), exec.GetRunId())
		if err != nil {
			return err
		}
		if end.closed {
			s.Closed(exec, end.status, end.result, end.failure)
		}
	}
	return nil
}

type chainOutcome struct {
	closed  bool
	status  enumspb.WorkflowExecutionStatus
	result  *commonpb.Payloads
	failure *failurepb.Failure
}

// chainEnd is how the chain that a workflow ID's run firstRunID started
// ended, or closed false while it runs. It follows the chain's runs to the
// last one, as a server's scheduler follows a workflow it watches: from the
// run the workflow ID's record names, or from the first run once the
// workflow ID has a newer chain. A chain whose runs are gone (deleted) has
// ended with no status, as a server's watcher reports a workflow it does
// not find.
func (f *Frontend) chainEnd(ctx context.Context, wfID, firstRunID string) (chainOutcome, error) {
	rec, err := readRecord[wfRecord](ctx, f.app.Storage(), wfPath(f.opts.Namespace, wfID))
	if err != nil {
		return chainOutcome{}, err
	}
	runID := firstRunID
	if rec != nil && rec.FirstRunID == firstRunID {
		if rec.Open {
			return chainOutcome{}, nil
		}
		runID = rec.RunID
	}
	for range 1000 {
		v, err := f.view(ctx, wfID, runID)
		if nf := (*serviceerror.NotFound)(nil); errors.As(err, &nf) {
			break
		}
		if err != nil {
			return chainOutcome{}, err
		}
		ev := v.closed
		if ev == nil {
			return chainOutcome{}, nil
		}
		if next := successorRun(ev); next != "" {
			runID = next
			continue
		}
		out := chainOutcome{closed: true, status: closeStatus(ev.GetEventType())}
		switch ev.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
			out.result = ev.GetWorkflowExecutionCompletedEventAttributes().GetResult()
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
			out.failure = ev.GetWorkflowExecutionFailedEventAttributes().GetFailure()
		}
		return out, nil
	}
	return chainOutcome{closed: true, status: enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED}, nil
}

// successorRun is the run a close event hands its chain to: continue as
// new, a retry, the next cron run. Empty when the chain ends.
func successorRun(ev *historypb.HistoryEvent) string {
	switch ev.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return ev.GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
		return ev.GetWorkflowExecutionCompletedEventAttributes().GetNewExecutionRunId()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
		return ev.GetWorkflowExecutionFailedEventAttributes().GetNewExecutionRunId()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
		return ev.GetWorkflowExecutionTimedOutEventAttributes().GetNewExecutionRunId()
	}
	return ""
}

// scheduleActions carries out what the buffer asks for now, in tx: starts,
// then (in later passes) cancels or terminates of tracked workflows. A start
// the frontend refuses (the workflow ID is running, an invalid request) is
// dropped, as a server's scheduler drops it.
func (f *Frontend) scheduleActions(tx context.Context, rec *schedRecord, now time.Time) error {
	s, st := rec.State, f.app.Storage()
	for {
		actions, again := s.Actions()
		for _, a := range actions {
			var err error
			switch a.Kind {
			case schedule.ActionStart:
				a.Start.RequestId = uuid.NewString()
				// Only a tracked start's end concerns the schedule.
				watch := rec.InstanceID
				if a.Overlapping {
					watch = ""
				}
				var res startResult
				res, err = f.startIn(tx, a.Start, nil, nil, watch)
				if refused := serviceerror.ServiceError(nil); errors.As(err, &refused) {
					f.log.Warn("schedule: start refused", "schedule", s.ID, "wf", a.Start.GetWorkflowId(), "error", err)
					again, err = true, nil
					continue
				}
				if err == nil {
					afterCommit(tx, st, func(context.Context) { f.started(res) })
					s.Started(a, res.runID, now)
				}
			case schedule.ActionCancel:
				err = f.cancelChain(tx, a.Execution, s.Identity())
			case schedule.ActionTerminate:
				err = f.terminateChain(tx, a.Execution, s.Identity())
			}
			if err != nil {
				return err
			}
		}
		if !again {
			return nil
		}
	}
}

// cancelChain asks the open run of a tracked chain to cancel. A server's
// scheduler names the workflow ID and the chain's first run ID, so a newer
// chain of the workflow ID is left alone.
func (f *Frontend) cancelChain(tx context.Context, exec *commonpb.WorkflowExecution, identity string) error {
	rec, _, err := lockRecord[wfRecord](tx, f.app.Storage(), wfPath(f.opts.Namespace, exec.GetWorkflowId()))
	if err != nil || rec == nil || !rec.Open || rec.FirstRunID != exec.GetRunId() {
		return err
	}
	return f.sendIn(tx, rec.RunID, InboxMessage{Kind: "cancel", Identity: identity, Reason: "cancelled by schedule overlap policy"})
}

// terminateChain terminates the open run of a tracked chain, as cancelChain
// cancels it.
func (f *Frontend) terminateChain(tx context.Context, exec *commonpb.WorkflowExecution, identity string) error {
	st := f.app.Storage()
	path := wfPath(f.opts.Namespace, exec.GetWorkflowId())
	rec, version, err := lockRecord[wfRecord](tx, st, path)
	if err != nil || rec == nil || !rec.Open || rec.FirstRunID != exec.GetRunId() {
		return err
	}
	if err := f.askHold(tx, rec.RunID); err != nil {
		return err
	}
	if err := f.terminateIn(tx, rec, "terminated by schedule overlap policy", identity, nil, nil); err != nil {
		return err
	}
	rec.Open, rec.Status = false, statusTerminated
	return writeRecord(tx, st, path, rec, version)
}

// notifySchedule wakes the schedule that started a chain, in the
// transaction that ends the chain. It takes no lock.
func (f *Frontend) notifySchedule(tx context.Context, rec *wfRecord) error {
	if rec.Schedule == "" {
		return nil
	}
	return f.sendIn(tx, rec.Schedule, InboxMessage{Kind: "wake"})
}

// armScheduleTimer replaces a schedule instance's timer with one that
// wakes it at wake (zero: no timer).
func (f *Frontend) armScheduleTimer(instanceID string, wake time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.schedTimers[instanceID]; t != nil {
		t.Stop()
		delete(f.schedTimers, instanceID)
	}
	if wake.IsZero() || f.stopped {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(time.Until(wake), func() {
		f.mu.Lock()
		current := f.schedTimers[instanceID] == t && !f.stopped
		if current {
			delete(f.schedTimers, instanceID)
		}
		f.mu.Unlock()
		if current {
			f.wakeSchedule(instanceID)
		}
	})
	f.schedTimers[instanceID] = t
}

// wakeSchedule puts a message in a schedule instance's inbox.
func (f *Frontend) wakeSchedule(instanceID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.inTx(ctx, func(tx context.Context) error {
		return f.sendIn(tx, instanceID, InboxMessage{Kind: "wake"})
	}); err != nil {
		f.log.Warn("schedule: wake", "instance", instanceID, "error", err)
	}
}

// schedulerNamespaceDivision is the server's scheduler.NamespaceDivision.
const schedulerNamespaceDivision = "TemporalScheduler"

// scheduleSearchAttributesForValidation is the search attribute map the
// server's CreateSchedule validates: it adds TemporalNamespaceDivision with
// payload.EncodeString(scheduler.NamespaceDivision) before unaliasing. The
// server mutates the request because the scheduler workflow carries the
// attributes; this frontend keeps the schedule's user-facing attributes in
// its record instead, so the division is added to a copy only for validation.
func scheduleSearchAttributesForValidation(attributes *commonpb.SearchAttributes) *commonpb.SearchAttributes {
	fields := make(map[string]*commonpb.Payload, len(attributes.GetIndexedFields())+1)
	for name, payload := range attributes.GetIndexedFields() {
		fields[name] = payload
	}
	data, _ := json.Marshal(schedulerNamespaceDivision)
	fields["TemporalNamespaceDivision"] = &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     data,
	}
	return &commonpb.SearchAttributes{IndexedFields: fields}
}

// validateScheduleStartSearchAttributes is the search attribute validation of
// the server's validateStartWorkflowArgsForSchedule: it unaliases and
// validates the start action's attributes without writing the unaliased names
// back, because the eventual start request is validated again then.
func (f *Frontend) validateScheduleStartSearchAttributes(ctx context.Context, startWorkflow *workflowpb.NewWorkflowExecutionInfo) error {
	if startWorkflow == nil {
		return nil
	}
	_, err := f.validateSearchAttributes(ctx, f.opts.Namespace, startWorkflow.GetSearchAttributes())
	return err
}

// validateScheduleSpecBeforeSearchAttributes compiles a present spec without
// validating the start action. The server canonicalizes the spec before it
// validates the schedule's own search attributes, while the action is checked
// only after them. schedule.New and schedule.Validate compile the spec again
// at their usual points; a spec that passes here passes there unchanged.
func validateScheduleSpecBeforeSearchAttributes(sched *schedulepb.Schedule) error {
	if sched == nil || sched.Spec == nil {
		return nil
	}
	if _, err := schedule.Compile(sched.Spec); err != nil {
		return fmt.Errorf("invalid schedule: %v", err)
	}
	return nil
}

// --- RPCs -------------------------------------------------------------------------

func (s *service) CreateSchedule(ctx context.Context, req *workflowservice.CreateScheduleRequest) (*workflowservice.CreateScheduleResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	id := req.GetScheduleId()
	if id == "" {
		return nil, errInvalid("ScheduleId is not set on request.")
	}
	if req.GetRequestId() == "" {
		return nil, errInvalid("RequestId is not set on request.")
	}
	now := f.scheduleNow()
	if err := validateScheduleSpecBeforeSearchAttributes(req.GetSchedule()); err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	// CreateSchedule canonicalizes the spec, validates the schedule's own
	// search attributes (with its namespace division), validates the start
	// action, and only then measures the scheduler workflow input.
	if _, err := f.validateSearchAttributes(ctx, f.opts.Namespace, scheduleSearchAttributesForValidation(req.GetSearchAttributes())); err != nil {
		return nil, err
	}
	state, err := schedule.New(f.opts.Namespace, namespaceID(f.opts.Namespace), id, req.GetSchedule(), req.GetInitialPatch(), now)
	if err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	if err := f.validateScheduleStartSearchAttributes(ctx, req.GetSchedule().GetAction().GetStartWorkflow()); err != nil {
		return nil, err
	}
	// This approximates the size check the server's history ValidateStart
	// makes on the scheduler workflow input: one payload of the internal
	// StartScheduleArgs proto. The memo check is the memo part of that same
	// ValidateStart.
	scheduleSize, err := approximateSchedulePayloadsSize(req.GetSchedule())
	if err != nil {
		return nil, err
	}
	if err := f.checkBlobSize(scheduleSize, f.opts.BlobSizeLimitWarn, f.opts.BlobSizeLimitError,
		"CreateSchedule", schedulerWorkflowIDPrefix+id, ""); err != nil {
		return nil, err
	}
	if err := f.checkBlobSize(protoSize(req.GetMemo()), f.opts.MemoSizeLimitWarn, f.opts.MemoSizeLimitError,
		"CreateSchedule", schedulerWorkflowIDPrefix+id, ""); err != nil {
		return nil, serviceerror.NewInvalidArgument("Memo size exceeds limit.")
	}
	rec := &schedRecord{Namespace: f.opts.Namespace, ScheduleID: id, InstanceID: uuid.NewString(), RequestID: req.GetRequestId(), State: state}
	if m := req.GetMemo(); len(m.GetFields()) > 0 {
		rec.Memo = pj(m)
	}
	if sa := req.GetSearchAttributes(); len(sa.GetIndexedFields()) > 0 {
		rec.SearchAttributes = pj(sa)
	}
	err = f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		path := schedPath(f.opts.Namespace, id)
		cur, _, err := lockRecord[schedRecord](tx, st, path)
		if err != nil {
			return err
		}
		if cur != nil {
			// A repeated request (the same request ID) succeeds, as a
			// repeated start of the server's scheduler workflow does.
			if cur.RequestID == req.GetRequestId() {
				return nil
			}
			return serviceerror.NewWorkflowExecutionAlreadyStarted(
				fmt.Sprintf("Workflow execution is already running. WorkflowId: %s%s, RunId: %s.", schedulerWorkflowIDPrefix, id, cur.InstanceID),
				req.GetRequestId(), cur.InstanceID)
		}
		data, err := json.Marshal(schedIn{Namespace: rec.Namespace, ScheduleID: id})
		if err != nil {
			return err
		}
		if err := st.CreateInstance(tx, &storage.WorkflowInstance{
			InstanceID: rec.InstanceID, WorkflowName: scheduleWorkflowName, Status: storage.StatusRunning,
			InputData: data, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		// Subscribed before anyone can wake it (as createRun does for a run).
		if err := st.SubscribeToChannel(tx, rec.InstanceID, inboxChannel(rec.InstanceID), storage.ChannelModeBroadcast); err != nil {
			return err
		}
		return writeRecord(tx, st, path, rec, 0)
	})
	if err != nil {
		return nil, err
	}
	f.app.WakeResumption()
	f.log.Info("schedule created", "schedule", id, "instance", rec.InstanceID)
	// The initial token, as a server answers before its scheduler workflow
	// has applied the initial patch.
	return &workflowservice.CreateScheduleResponse{ConflictToken: schedule.EncodeConflictToken(schedule.InitialConflictToken)}, nil
}

// readSchedule reads a schedule's record, or NotFound.
func (f *Frontend) readSchedule(ctx context.Context, ns, id string) (*schedRecord, error) {
	if err := f.checkNamespace(ns); err != nil {
		return nil, err
	}
	rec, err := readRecord[schedRecord](ctx, f.app.Storage(), schedPath(f.opts.Namespace, id))
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errScheduleNotFound()
	}
	return rec, nil
}

func (s *service) DescribeSchedule(ctx context.Context, req *workflowservice.DescribeScheduleRequest) (*workflowservice.DescribeScheduleResponse, error) {
	rec, err := s.f.readSchedule(ctx, req.GetNamespace(), req.GetScheduleId())
	if err != nil {
		return nil, err
	}
	sched, info, token := rec.State.Describe()
	memo, sa, err := rec.attributes()
	if err != nil {
		return nil, err
	}
	return &workflowservice.DescribeScheduleResponse{Schedule: sched, Info: info, ConflictToken: token, Memo: memo, SearchAttributes: sa}, nil
}

// changeSchedule changes a schedule under its record lock and wakes its
// instance. The action times that came are buffered first, with the
// schedule as it was, as a server's scheduler loop does before it handles a
// signal. A change whose request ID was applied already does nothing.
func (f *Frontend) changeSchedule(ctx context.Context, ns, id, requestID string, change func(rec *schedRecord, now time.Time) error) error {
	if err := f.checkNamespace(ns); err != nil {
		return err
	}
	return f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		path := schedPath(f.opts.Namespace, id)
		rec, version, err := lockRecord[schedRecord](tx, st, path)
		if err != nil {
			return err
		}
		if rec == nil {
			return errScheduleNotFound()
		}
		if rec.seen(requestID) {
			return nil
		}
		now := f.scheduleNow()
		rec.State.Advance(now)
		if err := change(rec, now); err != nil {
			return err
		}
		if err := writeRecord(tx, st, path, rec, version); err != nil {
			return err
		}
		return f.sendIn(tx, rec.InstanceID, InboxMessage{Kind: "wake"})
	})
}

// UpdateSchedule replaces the schedule. A stale conflict token drops the
// update without an error, as a server's scheduler workflow drops it after
// UpdateSchedule has answered.
func (s *service) UpdateSchedule(ctx context.Context, req *workflowservice.UpdateScheduleRequest) (*workflowservice.UpdateScheduleResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	// The server's UpdateSchedule canonicalizes the replacement, validates
	// its own search attributes, validates the start action, and then measures
	// the update input. Unlike CreateSchedule it adds no namespace division:
	// the update's attributes are upserted later.
	if err := validateScheduleSpecBeforeSearchAttributes(req.GetSchedule()); err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	if _, err := f.validateSearchAttributes(ctx, f.opts.Namespace, req.GetSearchAttributes()); err != nil {
		return nil, err
	}
	if err := schedule.Validate(req.GetSchedule()); err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	if err := f.validateScheduleStartSearchAttributes(ctx, req.GetSchedule().GetAction().GetStartWorkflow()); err != nil {
		return nil, err
	}
	// This approximates the server's measurement of its internal
	// FullUpdateRequest proto, as the server's UpdateSchedule does before
	// signaling the scheduler workflow.
	scheduleSize, err := approximateSchedulePayloadsSize(req.GetSchedule())
	if err != nil {
		return nil, err
	}
	if err := f.checkBlobSize(scheduleSize, f.opts.BlobSizeLimitWarn, f.opts.BlobSizeLimitError,
		"UpdateSchedule", schedulerWorkflowIDPrefix+req.GetScheduleId(), ""); err != nil {
		return nil, err
	}
	err = f.changeSchedule(ctx, req.GetNamespace(), req.GetScheduleId(), req.GetRequestId(), func(rec *schedRecord, now time.Time) error {
		err := rec.State.Update(req.GetSchedule(), schedule.DecodeConflictToken(req.GetConflictToken()), now)
		if errors.Is(err, schedule.ErrConflict) {
			f.log.Warn("schedule: an update conflicted with a concurrent change and is dropped", "schedule", rec.ScheduleID)
			return nil
		}
		if err != nil {
			return serviceerror.NewInvalidArgument(err.Error())
		}
		// Set fields replace the schedule's own; an empty one clears them.
		if sa := req.GetSearchAttributes(); sa != nil {
			rec.SearchAttributes = nil
			if len(sa.GetIndexedFields()) > 0 {
				rec.SearchAttributes = pj(sa)
			}
		}
		if m := req.GetMemo(); m != nil {
			rec.Memo = nil
			if len(m.GetFields()) > 0 {
				rec.Memo = pj(m)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &workflowservice.UpdateScheduleResponse{}, nil
}

func (s *service) PatchSchedule(ctx context.Context, req *workflowservice.PatchScheduleRequest) (*workflowservice.PatchScheduleResponse, error) {
	err := s.f.changeSchedule(ctx, req.GetNamespace(), req.GetScheduleId(), req.GetRequestId(), func(rec *schedRecord, now time.Time) error {
		rec.State.Patch(req.GetPatch(), now)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &workflowservice.PatchScheduleResponse{}, nil
}

// DeleteSchedule deletes the record; the instance's next step finds it gone
// and ends. The workflows the schedule started keep running.
func (s *service) DeleteSchedule(ctx context.Context, req *workflowservice.DeleteScheduleRequest) (*workflowservice.DeleteScheduleResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	var instanceID string
	err := f.inTx(ctx, func(tx context.Context) error {
		st := f.app.Storage()
		path := schedPath(f.opts.Namespace, req.GetScheduleId())
		rec, version, err := lockRecord[schedRecord](tx, st, path)
		if err != nil {
			return err
		}
		if rec == nil {
			return errScheduleNotFound()
		}
		instanceID = rec.InstanceID
		if err := st.FSDelete(tx, path, version); err != nil {
			return err
		}
		return f.sendIn(tx, rec.InstanceID, InboxMessage{Kind: "wake"})
	})
	if err != nil {
		return nil, err
	}
	f.armScheduleTimer(instanceID, time.Time{})
	f.log.Info("schedule deleted", "schedule", req.GetScheduleId(), "instance", instanceID)
	return &workflowservice.DeleteScheduleResponse{}, nil
}

func (s *service) ListScheduleMatchingTimes(ctx context.Context, req *workflowservice.ListScheduleMatchingTimesRequest) (*workflowservice.ListScheduleMatchingTimesResponse, error) {
	rec, err := s.f.readSchedule(ctx, req.GetNamespace(), req.GetScheduleId())
	if err != nil {
		return nil, err
	}
	if req.GetStartTime() == nil || req.GetEndTime() == nil {
		return nil, errInvalid("missing or invalid query")
	}
	res := &workflowservice.ListScheduleMatchingTimesResponse{}
	for _, t := range rec.State.MatchingTimes(req.GetStartTime().AsTime(), req.GetEndTime().AsTime()) {
		res.StartTime = append(res.StartTime, timestamppb.New(t))
	}
	return res, nil
}

// schedEntry is a schedule as List and Count filter it: its search
// attributes, ScheduleId and TemporalSchedulePaused.
type schedEntry struct {
	rec  *schedRecord
	vals visibility.Record
}

// matchSchedules are the namespace's schedules that a query matches, in
// List's order: the query's ORDER BY, else the newest first.
func (f *Frontend) matchSchedules(ctx context.Context, query string) ([]*schedEntry, error) {
	objs, err := f.app.Storage().FSListData(ctx, schedPrefix(f.opts.Namespace))
	if err != nil {
		return nil, err
	}
	types, err := f.searchAttributeTypes(ctx)
	if err != nil {
		return nil, err
	}
	// ScheduleId is the schedule's ID unless a custom search attribute of
	// that name is registered: a Temporal server then queries the custom
	// attribute (QueryConverter.convertColName).
	_, customScheduleID := types["ScheduleId"]
	if !customScheduleID {
		types["ScheduleId"] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
	}
	var entries []*schedEntry
	for _, o := range objs {
		rec := &schedRecord{}
		if err := json.Unmarshal(o.Data, rec); err != nil || rec.State == nil {
			f.log.Warn("schedules: a record does not decode", "path", o.Path, "error", err)
			continue
		}
		_, sa, err := rec.attributes()
		if err != nil {
			f.log.Warn("schedules: search attributes do not decode", "schedule", rec.ScheduleID, "error", err)
		}
		vals, used, err := visibility.DecodeSearchAttributes(sa, types)
		if err != nil {
			f.log.Warn("schedules: search attributes do not decode", "schedule", rec.ScheduleID, "error", err)
			vals = visibility.Record{}
		}
		for k, t := range used {
			if _, ok := types[k]; !ok {
				types[k] = t
			}
		}
		if !customScheduleID {
			vals["ScheduleId"] = rec.ScheduleID
		}
		vals["TemporalSchedulePaused"] = rec.State.Schedule.GetState().GetPaused()
		entries = append(entries, &schedEntry{rec: rec, vals: vals})
	}
	q, err := visibility.Parse(query, types)
	if err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	// As a Temporal server (scheduler.ValidateVisibilityQuery): a schedule
	// list may filter on custom attributes, ScheduleId and
	// TemporalSchedulePaused, none of the names the server keeps.
	for _, name := range q.Fields() {
		if visibility.IsReserved(name) && name != "TemporalSchedulePaused" {
			return nil, serviceerror.NewInvalidArgument(fmt.Sprintf("invalid query filter for schedules: cannot filter on %q", name))
		}
	}
	entries = slices.DeleteFunc(entries, func(e *schedEntry) bool { return !q.Match(e.vals) })
	slices.SortStableFunc(entries, func(a, b *schedEntry) int {
		if q.HasOrderBy() {
			if c := q.Compare(a.vals, b.vals); c != 0 {
				return c
			}
		} else if c := b.rec.State.Info.GetCreateTime().AsTime().Compare(a.rec.State.Info.GetCreateTime().AsTime()); c != 0 {
			return c
		}
		return cmp.Compare(a.rec.ScheduleID, b.rec.ScheduleID)
	})
	return entries, nil
}

// schedPageToken is where the next page of ListSchedules starts.
type schedPageToken struct {
	Offset int `json:"offset"`
}

func (s *service) ListSchedules(ctx context.Context, req *workflowservice.ListSchedulesRequest) (*workflowservice.ListSchedulesResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	var tok schedPageToken
	if len(req.GetNextPageToken()) > 0 {
		if err := json.Unmarshal(req.GetNextPageToken(), &tok); err != nil || tok.Offset < 0 {
			return nil, errInvalid("invalid page token")
		}
	}
	entries, err := f.matchSchedules(ctx, req.GetQuery())
	if err != nil {
		return nil, err
	}
	size := int(req.GetMaximumPageSize())
	if size <= 0 || size > maxPageSize {
		size = maxPageSize
	}
	registered, err := f.customSearchAttributeTypes(ctx)
	if err != nil {
		return nil, errSearchAttributeTypes(err)
	}
	res := &workflowservice.ListSchedulesResponse{}
	start := min(tok.Offset, len(entries))
	end := min(start+size, len(entries))
	for _, e := range entries[start:end] {
		memo, sa, err := e.rec.attributes()
		if err != nil {
			return nil, err
		}
		res.Schedules = append(res.Schedules, &schedulepb.ScheduleListEntry{
			ScheduleId: e.rec.ScheduleID, Memo: memo, SearchAttributes: listedSearchAttributes(sa, registered), Info: e.rec.State.ListInfo(),
		})
	}
	// As the workflow lists (page): a full page has a token.
	if end-start == size {
		res.NextPageToken, _ = json.Marshal(schedPageToken{Offset: end})
	}
	return res, nil
}

func (s *service) CountSchedules(ctx context.Context, req *workflowservice.CountSchedulesRequest) (*workflowservice.CountSchedulesResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	entries, err := s.f.matchSchedules(ctx, req.GetQuery())
	if err != nil {
		return nil, err
	}
	return &workflowservice.CountSchedulesResponse{Count: int64(len(entries))}, nil
}
