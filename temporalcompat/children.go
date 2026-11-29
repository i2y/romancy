package temporalcompat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/retry"
)

// Child workflows, and the commands that reach other executions.
//
// A StartChildWorkflowExecution, SignalExternalWorkflowExecution or
// RequestCancelExternalWorkflowExecution command leaves its initiated event
// in the round that records the task. The run then carries the command out
// in a transaction of its own, as a Temporal server's transfer task does,
// and the outcome (ChildWorkflowExecutionStarted,
// ExternalWorkflowExecutionSignaled, ...) is an input of its next task. A
// transfer is a romancy activity: it runs once, and a run that replays gets
// its recorded outcome.
//
// A child that closes tells its parent in the transaction that closes it: a
// "child" message to the inbox of the parent's run. When a parent closes,
// its run applies the parent close policy to its open children, one child
// per transaction (closeSteps), before its romancy instance ends.
//
// Locks: a transaction takes the record of one workflow ID, and after it at
// most the record of that run's parent. Nothing takes a child's record
// while it holds its parent's, so two transactions never wait for each
// other's records: PostgreSQL and MySQL would abort one of them, and the
// abort is not a write conflict that romancy retries.

// namespaceID is the ID of the namespace this frontend serves: stable for a
// name, as a server's namespace ID is for the life of the namespace.
func namespaceID(ns string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("romancy-temporalcompat:"+ns)).String()
}

// execRef is a workflow execution in an inbox message; a child's close
// names the first run of the child's chain too.
type execRef struct {
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id,omitempty"`
	FirstRunID string `json:"first_run_id,omitempty"`
}

func (e *execRef) proto() *commonpb.WorkflowExecution {
	if e == nil {
		return nil
	}
	return &commonpb.WorkflowExecution{WorkflowId: e.WorkflowID, RunId: e.RunID}
}

// parentNote is the parent of a run, for the message its close sends.
type parentNote struct {
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
	Initiated  int64  `json:"initiated"` // the parent's StartChildWorkflowExecutionInitiated event
}

// parentOf is the parent of a run that a parent started (nil otherwise).
func parentOf(attrs *historypb.WorkflowExecutionStartedEventAttributes) *parentNote {
	p := attrs.GetParentWorkflowExecution()
	if p.GetWorkflowId() == "" {
		return nil
	}
	return &parentNote{WorkflowID: p.GetWorkflowId(), RunID: p.GetRunId(), Initiated: attrs.GetParentInitiatedEventId()}
}

// childLink is what a child's start records about its parent (startIn).
type childLink struct {
	parent    *commonpb.WorkflowExecution
	initiated int64
	root      *commonpb.WorkflowExecution
}

// childState is a child workflow the run initiated whose close it has not
// recorded.
type childState struct {
	event *historypb.HistoryEvent // StartChildWorkflowExecutionInitiated
	attrs *historypb.StartChildWorkflowExecutionInitiatedEventAttributes
	// transferred: the start was carried out; its outcome is recorded or
	// waits in r.carry.
	transferred bool
	runID       string // the run the start created ("" until then, or when it failed)
	started     int64  // the ChildWorkflowExecutionStarted event (0 until recorded)
	closing     bool   // its close waits in r.carry
}

// externalState is a signal or a cancel request to another execution whose
// outcome the run has not recorded.
type externalState struct {
	event       *historypb.HistoryEvent // the initiated event
	transferred bool
}

// transferIn is a transfer: the initiated event to carry out, and the run
// that initiated it.
type transferIn struct {
	Namespace  string          `json:"namespace"`
	WorkflowID string          `json:"workflow_id"`
	RunID      string          `json:"run_id"`
	Root       *execRef        `json:"root,omitempty"` // the run's root execution (nil: the run is its own)
	Initiated  json.RawMessage `json:"initiated"`      // protojson HistoryEvent
	// Original is set for a child that a reset run's history initiated
	// before the reset point (ResetStart.Point): the run's
	// OriginalExecutionRunId. The base run may have started the child
	// (verifyChild).
	Original string `json:"original,omitempty"`
}

// transferOut is a transfer's outcome: the event the run records next. It
// is empty when the transfer was dropped because the run had closed.
type transferOut struct {
	Event json.RawMessage `json:"event,omitempty"` // protojson HistoryEvent without an ID
}

func transferID(initiated int64) string    { return fmt.Sprintf("transfer:%d", initiated) }
func parentCloseID(initiated int64) string { return fmt.Sprintf("parent_close:%d", initiated) }

// abortOn makes an error that is not a write conflict abort the run: a
// transfer or a round is never recorded as failed.
func abortOn(what string, err error) error {
	if err == nil || storage.IsWriteConflict(err) || errors.Is(err, storage.ErrFSConflict) || errors.Is(err, errRetryTx) {
		return err
	}
	return fmt.Errorf("%s: %v: %w", what, err, romancy.ErrRunAborted)
}

// kernelRetry runs the body of a transfer or a round again after a write
// conflict (romancy restarts SQLite's at once; this covers the rest).
var kernelRetry = &retry.Policy{
	MaxAttempts: 1000, InitialInterval: 5 * time.Millisecond, Multiplier: 1.5, MaxInterval: 200 * time.Millisecond,
}

// afterCommit runs fn once tx commits, outside the transaction; a rollback
// drops it.
func afterCommit(tx context.Context, st storage.Storage, fn func(ctx context.Context)) {
	ctx := context.WithoutCancel(storage.WithoutTransaction(tx))
	_ = st.RegisterPostCommitCallback(tx, func() error {
		fn(ctx)
		return nil
	})
}

// transfer carries out an initiated event, in the activity's transaction.
func (f *Frontend) transfer(tx context.Context, in transferIn) (transferOut, error) {
	ev := &historypb.HistoryEvent{}
	if err := decodeInto(in.Initiated, ev); err != nil {
		return transferOut{}, abortOn("transfer", err)
	}
	what := fmt.Sprintf("transfer %d %s", ev.GetEventId(), ev.GetEventType())
	// A Temporal server drops the transfers of a closed execution: it
	// starts no child once the parent closed, whatever the child's parent
	// close policy (processStartChildExecution).
	rr, err := readRecord[runRecord](tx, f.app.Storage(), runPath(in.Namespace, in.RunID))
	if err != nil {
		return transferOut{}, abortOn(what, err)
	}
	if rr == nil || rr.Status != statusRunning {
		return transferOut{}, nil
	}
	var out *historypb.HistoryEvent
	switch a := ev.Attributes.(type) {
	case *historypb.HistoryEvent_StartChildWorkflowExecutionInitiatedEventAttributes:
		out, err = f.startChild(tx, in, ev, a.StartChildWorkflowExecutionInitiatedEventAttributes)
	case *historypb.HistoryEvent_SignalExternalWorkflowExecutionInitiatedEventAttributes:
		out, err = f.signalExternal(tx, in, ev.GetEventId(), a.SignalExternalWorkflowExecutionInitiatedEventAttributes)
	case *historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionInitiatedEventAttributes:
		out, err = f.cancelExternal(tx, in, ev.GetEventId(), a.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes)
	default:
		err = fmt.Errorf("not a transfer")
	}
	if err != nil {
		return transferOut{}, abortOn(what, err)
	}
	return transferOut{Event: pj(out)}, nil
}

func (f *Frontend) startChild(tx context.Context, in transferIn, ev *historypb.HistoryEvent, a *historypb.StartChildWorkflowExecutionInitiatedEventAttributes) (*historypb.HistoryEvent, error) {
	initiated := ev.GetEventId()
	// As the server's transfer task, the child's start carries the
	// initiated event's user metadata, and a request ID of its own (the
	// server makes one when it records the initiated event; this one is
	// derived from that event, so a retried transfer gets it again).
	req := &workflowservice.StartWorkflowExecutionRequest{
		Namespace: f.opts.Namespace, WorkflowId: a.GetWorkflowId(), WorkflowType: a.GetWorkflowType(),
		TaskQueue: a.GetTaskQueue(), Input: a.GetInput(), Header: a.GetHeader(),
		WorkflowExecutionTimeout: a.GetWorkflowExecutionTimeout(), WorkflowRunTimeout: a.GetWorkflowRunTimeout(),
		WorkflowTaskTimeout: a.GetWorkflowTaskTimeout(), WorkflowIdReusePolicy: a.GetWorkflowIdReusePolicy(),
		RetryPolicy: a.GetRetryPolicy(), CronSchedule: a.GetCronSchedule(), Memo: a.GetMemo(),
		SearchAttributes: a.GetSearchAttributes(), Priority: a.GetPriority(), UserMetadata: ev.GetUserMetadata(),
		RequestId: uuid.NewSHA1(uuid.NameSpaceURL, fmt.Appendf(nil, "temporalcompat:child:%s:%d", in.RunID, initiated)).String(),
	}
	link := &childLink{
		parent:    &commonpb.WorkflowExecution{WorkflowId: in.WorkflowID, RunId: in.RunID},
		initiated: initiated, root: in.Root.proto(),
	}
	if link.root == nil {
		link.root = link.parent
	}
	if in.Original != "" {
		first, ok, err := f.verifyChild(tx, in, a.GetWorkflowId())
		if err != nil {
			return nil, err
		}
		if ok {
			// As the server records the start of the child it found: the
			// first run of the child's chain.
			return newEvent(time.Now(), &historypb.ChildWorkflowExecutionStartedEventAttributes{
				Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(), InitiatedEventId: initiated,
				WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: a.GetWorkflowId(), RunId: first},
				WorkflowType:      a.GetWorkflowType(), Header: a.GetHeader(),
			}), nil
		}
	}
	res, err := f.startIn(tx, req, nil, link, "")
	var exists *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &exists) {
		return newEvent(time.Now(), &historypb.StartChildWorkflowExecutionFailedEventAttributes{
			Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(), WorkflowId: a.GetWorkflowId(), WorkflowType: a.GetWorkflowType(),
			Cause: enumspb.START_CHILD_WORKFLOW_EXECUTION_FAILED_CAUSE_WORKFLOW_ALREADY_EXISTS,
			// As the server's AddStartChildWorkflowExecutionFailedEvent:
			// WorkflowTaskCompletedEventId is empty ("not used at all").
			Control: a.GetControl(), InitiatedEventId: initiated, //nolint:staticcheck // Control correlates the SDK's command
		}), nil
	}
	if err != nil {
		return nil, err
	}
	afterCommit(tx, f.app.Storage(), func(context.Context) { f.started(res) })
	return newEvent(time.Now(), &historypb.ChildWorkflowExecutionStartedEventAttributes{
		Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(), InitiatedEventId: initiated,
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: a.GetWorkflowId(), RunId: res.runID},
		WorkflowType:      a.GetWorkflowType(), Header: a.GetHeader(),
	}), nil
}

// verifyChild is a Temporal server's verifyChildWorkflow: for a child that
// a reset run's history initiated before the reset point, the current run
// of the child's workflow ID is that child when its parent is the run the
// resets began from (in.Original), or a run whose resets began from it too.
// It returns the first run of that child's chain; ok is false when there
// is none, and the child is started.
func (f *Frontend) verifyChild(tx context.Context, in transferIn, childID string) (first string, ok bool, err error) {
	st := f.app.Storage()
	rec, err := readRecord[wfRecord](tx, st, wfPath(f.opts.Namespace, childID))
	if err != nil || rec == nil {
		return "", false, err
	}
	rr, err := readRecord[runRecord](tx, st, runPath(f.opts.Namespace, rec.RunID))
	if err != nil || rr == nil || rr.ParentWorkflowID != in.WorkflowID {
		return "", false, err
	}
	if rr.ParentRunID != in.Original {
		prr, err := readRecord[runRecord](tx, st, runPath(f.opts.Namespace, rr.ParentRunID))
		if err != nil || prr == nil || prr.OriginalRunID != in.Original {
			return "", false, err
		}
	}
	return rec.FirstRunID, true, nil
}

// reach takes the record lock of the execution a signal or a cancel request
// names and returns its open run; ok is false when there is none (no such
// workflow, its run closed, or, for a request only to a child, it is not a
// child of the run that sent it).
func (f *Frontend) reach(tx context.Context, in transferIn, target *commonpb.WorkflowExecution, childOnly bool) (runID string, ok bool, err error) {
	rec, _, ok, err := f.openTarget(tx, target)
	if err != nil || !ok {
		return "", false, err
	}
	if ok, err = f.childOf(tx, in, rec, childOnly); err != nil || !ok {
		return "", false, err
	}
	return rec.RunID, true, nil
}

// openTarget takes the record lock of the workflow ID an external command
// names and returns it with its open run; ok is false when there is none.
func (f *Frontend) openTarget(tx context.Context, target *commonpb.WorkflowExecution) (rec *wfRecord, version int64, ok bool, err error) {
	rec, version, err = f.openRun(tx, target)
	var notFound *serviceerror.NotFound
	if errors.As(err, &notFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	return rec, version, true, nil
}

// childOf reports whether a command that reaches only a child of the run
// (childOnly) reaches rec's run.
func (f *Frontend) childOf(tx context.Context, in transferIn, rec *wfRecord, childOnly bool) (bool, error) {
	if !childOnly {
		return true, nil
	}
	rr, err := readRecord[runRecord](tx, f.app.Storage(), runPath(f.opts.Namespace, rec.RunID))
	if err != nil {
		return false, err
	}
	return rr != nil && rr.ParentWorkflowID == in.WorkflowID && rr.ParentRunID == in.RunID, nil
}

// sendIn puts a message into the inbox of a run whose record tx holds, and
// wakes the run after the commit.
func (f *Frontend) sendIn(tx context.Context, runID string, m InboxMessage) error {
	st := f.app.Storage()
	if _, err := publishInbox(tx, st, runID, m); err != nil {
		return err
	}
	afterCommit(tx, st, func(ctx context.Context) { f.wakeRun(ctx, runID) })
	return nil
}

func (f *Frontend) signalExternal(tx context.Context, in transferIn, initiated int64, a *historypb.SignalExternalWorkflowExecutionInitiatedEventAttributes) (*historypb.HistoryEvent, error) {
	target := a.GetWorkflowExecution()
	failed := func(cause enumspb.SignalExternalWorkflowExecutionFailedCause) *historypb.HistoryEvent {
		return newEvent(time.Now(), &historypb.SignalExternalWorkflowExecutionFailedEventAttributes{
			Cause:                        cause,
			WorkflowTaskCompletedEventId: a.GetWorkflowTaskCompletedEventId(), Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(),
			WorkflowExecution: target, InitiatedEventId: initiated, Control: a.GetControl(), //nolint:staticcheck // Control correlates the SDK's command
		})
	}
	if target.GetWorkflowId() == in.WorkflowID {
		// As a Temporal server's transfer task (processSignalExecution):
		// a run's own workflow ID, whatever run the command names.
		return failed(enumspb.SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND), nil
	}
	rec, version, ok, err := f.openTarget(tx, target)
	if err != nil {
		return nil, err
	}
	if !ok {
		return failed(enumspb.SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND), nil
	}
	// As the server's history SignalWorkflowExecution, whose
	// InvalidArgument the signal's transfer task reports as this cause: the
	// signal count before the parent check.
	if f.signalsLimitReached(rec) {
		return failed(enumspb.SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_SIGNAL_COUNT_LIMIT_EXCEEDED), nil
	}
	if ok, err := f.childOf(tx, in, rec, a.GetChildWorkflowOnly()); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return failed(enumspb.SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND), nil
	}
	m := InboxMessage{
		Kind: "signal", Name: a.GetSignalName(), Input: pj(a.GetInput()), Header: pj(a.GetHeader()),
		Identity: identityHistoryService, External: &execRef{WorkflowID: in.WorkflowID, RunID: in.RunID},
	}
	sent, err := f.takeSignal(tx, rec, version, m, "")
	if err != nil {
		return nil, err
	}
	st := f.app.Storage()
	afterCommit(tx, st, func(ctx context.Context) { f.wakeRun(ctx, sent.runID) })
	return newEvent(time.Now(), &historypb.ExternalWorkflowExecutionSignaledEventAttributes{
		InitiatedEventId: initiated, Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(),
		WorkflowExecution: target, Control: a.GetControl(), //nolint:staticcheck // Control correlates the SDK's command
	}), nil
}

func (f *Frontend) cancelExternal(tx context.Context, in transferIn, initiated int64, a *historypb.RequestCancelExternalWorkflowExecutionInitiatedEventAttributes) (*historypb.HistoryEvent, error) {
	target := a.GetWorkflowExecution()
	var runID string
	var ok bool
	var err error
	// As a Temporal server's transfer task (processCancelExecution), a
	// run's own workflow ID is not found, whatever run the command names.
	if target.GetWorkflowId() != in.WorkflowID {
		if runID, ok, err = f.reach(tx, in, target, a.GetChildWorkflowOnly()); err != nil {
			return nil, err
		}
	}
	if !ok {
		return newEvent(time.Now(), &historypb.RequestCancelExternalWorkflowExecutionFailedEventAttributes{
			Cause:                        enumspb.CANCEL_EXTERNAL_WORKFLOW_EXECUTION_FAILED_CAUSE_EXTERNAL_WORKFLOW_EXECUTION_NOT_FOUND,
			WorkflowTaskCompletedEventId: a.GetWorkflowTaskCompletedEventId(), Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(),
			WorkflowExecution: target, InitiatedEventId: initiated, Control: a.GetControl(), //nolint:staticcheck // Control correlates the SDK's command
		}), nil
	}
	m := InboxMessage{
		Kind: "cancel", Reason: a.GetReason(), Identity: identityHistoryService,
		External: &execRef{WorkflowID: in.WorkflowID, RunID: in.RunID}, ExternalInitiated: initiated,
	}
	if err := f.sendIn(tx, runID, m); err != nil {
		return nil, err
	}
	return newEvent(time.Now(), &historypb.ExternalWorkflowExecutionCancelRequestedEventAttributes{
		InitiatedEventId: initiated, Namespace: a.GetNamespace(), NamespaceId: a.GetNamespaceId(), WorkflowExecution: target,
	}), nil
}

// parentCloseIn applies a parent close policy to one child.
type parentCloseIn struct {
	Namespace  string `json:"namespace"`
	Parent     execRef
	WorkflowID string `json:"workflow_id"`  // the child's
	FirstRunID string `json:"first_run_id"` // the run the parent's start created: the first of the child's chain
	Policy     int32  `json:"policy"`
}

// parentClose terminates a child, or asks it to cancel, when the run the
// parent started is still the first run of the child's open chain. A
// terminate holds the child's driver still (withFrozen), as a terminate
// request does: the task in flight and the inputs it took are written
// before the terminated event, as a Temporal server writes them. The
// transaction is therefore the activity's own, which is idempotent: a
// replay finds the child closed.
func (f *Frontend) parentClose(ctx context.Context, in parentCloseIn) (struct{}, error) {
	held := ""
	if enumspb.ParentClosePolicy(in.Policy) == enumspb.PARENT_CLOSE_POLICY_TERMINATE {
		held = f.openRunID(ctx, &commonpb.WorkflowExecution{WorkflowId: in.WorkflowID})
	}
	err := f.withFrozen(ctx, held, func(ctx context.Context) error {
		return f.inTx(ctx, func(tx context.Context) error { return f.parentCloseIn(tx, in) })
	})
	return struct{}{}, abortOn("parent close policy", err)
}

// parentCloseIn is parentClose's transaction.
func (f *Frontend) parentCloseIn(tx context.Context, in parentCloseIn) error {
	st := f.app.Storage()
	path := wfPath(in.Namespace, in.WorkflowID)
	rec, version, err := lockRecord[wfRecord](tx, st, path)
	if err != nil || rec == nil || !rec.Open || rec.FirstRunID != in.FirstRunID {
		return err
	}
	switch enumspb.ParentClosePolicy(in.Policy) {
	case enumspb.PARENT_CLOSE_POLICY_TERMINATE:
		if err := f.terminateIn(tx, rec, "by parent close policy", identityHistoryService, nil, nil); err != nil {
			return err
		}
		rec.Open, rec.Status = false, statusTerminated
		return writeRecord(tx, st, path, rec, version)
	case enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL:
		parent := in.Parent
		return f.sendIn(tx, rec.RunID, InboxMessage{Kind: "cancel", Identity: identityHistoryService, External: &parent})
	}
	return nil
}

// terminateIn terminates the current run of a workflow ID whose record tx
// holds; the caller then updates the record. The run's parent hears of it
// in the same transaction. A run that started children applies its parent
// close policy before its romancy instance ends: it is woken with a
// "terminated" message. Any other run's instance is cancelled here.
func (f *Frontend) terminateIn(tx context.Context, rec *wfRecord, reason, identity string, details *commonpb.Payloads, links []*commonpb.Link) error {
	st := f.app.Storage()
	ns, runID := rec.Namespace, rec.RunID
	at := time.Now().UTC()
	term := terminateRecord{Reason: reason, Identity: identity, Details: pj(details), At: at, Links: linksJSON(links)}
	var historyLength int64
	if fz := frozenIn(tx, runID); fz != nil {
		// The run's driver holds still (withFrozen): the round in flight
		// is written before the terminated event, as a Temporal server
		// writes it (TerminateWorkflow).
		held, err := fz.heldEvents(tx, st)
		if err != nil {
			return err
		}
		if len(held.events) > 0 {
			term.Events = pj(&historypb.History{Events: withTaskIDs(held.events)})
		}
		historyLength = held.next
	}
	term.TaskID = nextTaskID()
	data, err := json.Marshal(term)
	if err != nil {
		return err
	}
	if err := st.AppendHistory(tx, &storage.HistoryEvent{
		InstanceID: runID, ActivityID: "terminate", EventType: storage.HistoryActivityCompleted, EventData: data, DataType: "json",
	}); err != nil {
		return err
	}
	inst, err := st.GetInstance(tx, runID)
	if err != nil {
		return err
	}
	if inst != nil {
		var in StartInput
		attrs := &historypb.WorkflowExecutionStartedEventAttributes{}
		if err := json.Unmarshal(inst.InputData, &in); err == nil && decodeInto(in.Attrs, attrs) == nil {
			closeEv := newEvent(at, &historypb.WorkflowExecutionTerminatedEventAttributes{Reason: reason, Identity: identity, Details: details})
			child := execRef{WorkflowID: rec.WorkflowID, RunID: runID, FirstRunID: rec.FirstRunID}
			if err := f.notifyParent(tx, ns, parentOf(attrs), child, closeEv); err != nil {
				return err
			}
		}
	}
	if err := f.notifySchedule(tx, rec); err != nil {
		return err
	}
	afterCommit(tx, st, func(context.Context) { f.runTerminated(runID) })
	if rec.Children {
		if err := f.sendIn(tx, runID, InboxMessage{Kind: "terminated"}); err != nil {
			return err
		}
	} else {
		if err := st.CancelInstance(tx, runID, "temporal: terminated: "+reason); err != nil && !errors.Is(err, storage.ErrWorkflowNotCancellable) {
			return err
		}
		afterCommit(tx, st, func(context.Context) { f.poke(runID) })
	}
	return closeRun(tx, st, ns, runID, statusTerminated, at, historyLength, "")
}

// notifyParent tells a run's parent that the run closed, in the transaction
// that closes it: a "child" message to the inbox of the parent's run when
// that run is still the open run of its workflow ID, or when a reset closed
// it and the run the reset made (or that run's reset, and so on) is, as a
// Temporal server's RecordChildExecutionCompleted follows the closed
// parent's ResetRunId; that run takes the message if it has the child
// pending. (A parent that closed otherwise has applied its close policy to
// the child, or applies it.) It takes the parent's record lock after the
// caller's lock on the child's record.
func (f *Frontend) notifyParent(tx context.Context, ns string, p *parentNote, child execRef, closeEv *historypb.HistoryEvent) error {
	if p == nil || closeEv.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW {
		return nil
	}
	st := f.app.Storage()
	prec, _, err := lockRecord[wfRecord](tx, st, wfPath(ns, p.WorkflowID))
	if err != nil {
		return err
	}
	if prec == nil || !prec.Open {
		return nil
	}
	if prec.RunID != p.RunID {
		reached, err := f.resetReaches(tx, ns, p.RunID, prec.RunID)
		if err != nil || !reached {
			return err
		}
	}
	c := child
	return f.sendIn(tx, prec.RunID, InboxMessage{Kind: "child", Initiated: p.Initiated, Child: &c, Event: pj(closeEv)})
}

// maxResetRedirects bounds the resets a child's close follows to its
// parent's open run, a Temporal server's maxResetRedirectCount.
const maxResetRedirects = 100

// resetReaches reports whether the resets of run from, one after the
// other, lead to run to.
func (f *Frontend) resetReaches(tx context.Context, ns, from, to string) (bool, error) {
	for range maxResetRedirects {
		rr, err := readRecord[runRecord](tx, f.app.Storage(), runPath(ns, from))
		if err != nil || rr == nil || rr.ResetRunID == "" {
			return false, err
		}
		if from = rr.ResetRunID; from == to {
			return true, nil
		}
	}
	return false, nil
}

// --- the run's side ---------------------------------------------------------

// transfers carries out the initiated events whose outcome the run has not
// taken, in event order, and returns the outcomes: each a change of its own
// (madeHere), as each is a transfer task's on a Temporal server.
func (r *run) transfers() ([]*historypb.HistoryEvent, error) {
	var ids []int64
	for id, c := range r.children {
		if !c.transferred {
			ids = append(ids, id)
		}
	}
	for id, x := range r.externals {
		if !x.transferred {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []*historypb.HistoryEvent
	for _, id := range ids {
		ev, err := r.transfer(id)
		if err != nil {
			return nil, err
		}
		if ev != nil {
			out = append(out, r.madeHere([]*historypb.HistoryEvent{ev})...)
		}
	}
	return out, nil
}

// transfer runs the transfer activity of an initiated event and takes its
// outcome (nil when it was dropped).
func (r *run) transfer(id int64) (*historypb.HistoryEvent, error) {
	c, x := r.children[id], r.externals[id]
	var initiated *historypb.HistoryEvent
	switch {
	case c != nil:
		initiated = c.event
	case x != nil:
		initiated = x.event
	default:
		return nil, nil
	}
	in := transferIn{Namespace: r.ns, WorkflowID: r.wfID, RunID: r.runID, Initiated: pj(initiated)}
	if root := r.attrs.GetRootWorkflowExecution(); root.GetWorkflowId() != "" {
		in.Root = &execRef{WorkflowID: root.GetWorkflowId(), RunID: root.GetRunId()}
	}
	if orig := r.attrs.GetOriginalExecutionRunId(); c != nil && r.in.Reset != nil && id <= r.in.Reset.Point && orig != "" && orig != r.runID {
		in.Original = orig
	}
	act := r.ctx
	if c != nil {
		if fz := r.freezeForChild(initiated, id); fz != nil {
			defer fz.end()
			act = r.ctx.WithContext(context.WithValue(r.ctx.Context(), frozenKey{}, fz))
		}
	}
	res, err := r.f.transferAct.Execute(act, in, romancy.WithActivityID(transferID(id)))
	if err != nil {
		return nil, err
	}
	if c != nil {
		c.transferred = true
	} else {
		x.transferred = true
	}
	if len(res.Event) == 0 {
		return nil, nil
	}
	ev := &historypb.HistoryEvent{}
	if err := decodeInto(res.Event, ev); err != nil {
		return nil, errHistory("%s: %v", transferID(id), err)
	}
	if a := ev.GetChildWorkflowExecutionStartedEventAttributes(); a != nil && c != nil {
		c.runID = a.GetWorkflowExecution().GetRunId()
	}
	r.log.Info("transfer", "event", describe(initiated), "outcome", ev.GetEventType().String())
	return ev, nil
}

// closeSteps applies the parent close policy of a run that closed to its
// children: a TERMINATE child is terminated, a REQUEST_CANCEL child is
// asked to cancel. As on a Temporal server, a child the closing task
// initiated is not started, whatever its policy, and signals and cancel
// requests the closing task sent are dropped.
func (r *run) closeSteps() error {
	ids := make([]int64, 0, len(r.children))
	for id := range r.children {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		c := r.children[id]
		if c.closing {
			continue
		}
		policy := c.attrs.GetParentClosePolicy()
		if !c.transferred {
			// A start the run carried out before it closed is recorded as an
			// activity even when no round recorded its outcome.
			if _, ran := r.ctx.GetCachedResultRaw(transferID(id)); !ran {
				continue
			}
			if _, err := r.transfer(id); err != nil {
				return err
			}
		}
		if c.runID == "" || policy == enumspb.PARENT_CLOSE_POLICY_ABANDON || r.resetClose {
			// As the server's processCloseExecution: a run that a reset
			// terminated leaves its children to the run the reset made,
			// which takes them over.
			continue
		}
		in := parentCloseIn{
			Namespace: r.ns, Parent: execRef{WorkflowID: r.wfID, RunID: r.runID},
			WorkflowID: c.attrs.GetWorkflowId(), FirstRunID: c.runID, Policy: int32(policy),
		}
		if _, err := r.f.parentCloseAct.Execute(r.ctx, in, romancy.WithActivityID(parentCloseID(id))); err != nil {
			return err
		}
		r.log.Info("parent close policy applied", "child", c.attrs.GetWorkflowId(), "policy", policy.String())
	}
	return nil
}

// freezeForChild holds still the run a child's start terminates (the open
// run of the child's workflow ID, when the start's reuse policy is
// TERMINATE_IF_RUNNING), as a start request that terminates a run does
// (withFrozen), unless the transfer is recorded (a replay) or that run is
// this one. The transfer's transaction cannot be tried again with a new
// snapshot: it writes the one it has, stale or not (frozenRun.last).
func (r *run) freezeForChild(initiated *historypb.HistoryEvent, id int64) *frozenRun {
	a := initiated.GetStartChildWorkflowExecutionInitiatedEventAttributes()
	if a.GetWorkflowIdReusePolicy() != enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING { //nolint:staticcheck // deprecated, still sent by older clients
		return nil
	}
	if _, recorded := r.ctx.GetCachedResult(transferID(id)); recorded {
		return nil
	}
	runID := r.f.openRunID(r.ctx.Context(), &commonpb.WorkflowExecution{WorkflowId: a.GetWorkflowId()})
	if runID == "" || runID == r.runID {
		return nil
	}
	fz := r.f.freezeRun(r.ctx.Context(), runID)
	if fz != nil {
		fz.last = true
	}
	return fz
}

// childEvent is the event of a child's close message, or nil when the run
// has no such open child.
func (r *run) childEvent(m InboxMessage) []*historypb.HistoryEvent {
	events := r.childEvents(m)
	if len(events) == 0 {
		return nil
	}
	c := r.children[m.Initiated]
	c.closing = true
	if len(events) == 2 { // the start came with the close: no transfer starts the child
		c.transferred, c.runID = true, events[0].GetChildWorkflowExecutionStartedEventAttributes().GetWorkflowExecution().GetRunId()
	}
	return events
}

// childEvents are the events of a child's close (InboxMessage Kind child),
// none for a child the run does not wait for; childEvent takes them. A
// close that comes before the run recorded or took the child's start, as a
// reset run's can, comes after a start event, as a Temporal server's
// RecordChildExecutionCompleted records the start first
// (recordStartedEventIfMissing), with the first run of the child's chain.
func (r *run) childEvents(m InboxMessage) []*historypb.HistoryEvent {
	ev := r.childClosedEvent(m)
	if ev == nil {
		return nil
	}
	c := r.children[m.Initiated]
	if c.runID != "" || c.started != 0 {
		return []*historypb.HistoryEvent{ev}
	}
	started := newEvent(ev.GetEventTime().AsTime(), &historypb.ChildWorkflowExecutionStartedEventAttributes{
		Namespace: c.attrs.GetNamespace(), NamespaceId: c.attrs.GetNamespaceId(), InitiatedEventId: m.Initiated,
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: m.Child.WorkflowID, RunId: cmp.Or(m.Child.FirstRunID, m.Child.RunID)},
		WorkflowType:      c.attrs.GetWorkflowType(), Header: c.attrs.GetHeader(),
	})
	return []*historypb.HistoryEvent{started, ev}
}

// childClosedEvent is the close event of a child's close (InboxMessage
// Kind child), nil for one the run does not wait for: as on a Temporal
// server, a close from a chain other than the child's started run
// (ChildFirstExecutionRunId) is not the child's.
func (r *run) childClosedEvent(m InboxMessage) *historypb.HistoryEvent {
	c := r.children[m.Initiated]
	if c == nil || c.closing || m.Child == nil || m.Child.WorkflowID != c.attrs.GetWorkflowId() {
		return nil
	}
	if c.runID != "" && m.Child.FirstRunID != "" && m.Child.FirstRunID != c.runID {
		return nil
	}
	closed := &historypb.HistoryEvent{}
	if err := decodeInto(m.Event, closed); err != nil {
		r.log.Warn("child close message", "error", err)
		return nil
	}
	ns, nsID, typ, exec := c.attrs.GetNamespace(), c.attrs.GetNamespaceId(), c.attrs.GetWorkflowType(), m.Child.proto()
	now := time.Now()
	var ev *historypb.HistoryEvent
	switch a := closed.Attributes.(type) {
	case *historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes:
		ev = newEvent(now, &historypb.ChildWorkflowExecutionCompletedEventAttributes{
			Result: a.WorkflowExecutionCompletedEventAttributes.GetResult(), Namespace: ns, NamespaceId: nsID,
			WorkflowExecution: exec, WorkflowType: typ, InitiatedEventId: m.Initiated, StartedEventId: c.started,
		})
	case *historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes:
		ev = newEvent(now, &historypb.ChildWorkflowExecutionFailedEventAttributes{
			Failure: a.WorkflowExecutionFailedEventAttributes.GetFailure(), Namespace: ns, NamespaceId: nsID,
			WorkflowExecution: exec, WorkflowType: typ, InitiatedEventId: m.Initiated, StartedEventId: c.started,
			RetryState: a.WorkflowExecutionFailedEventAttributes.GetRetryState(),
		})
	case *historypb.HistoryEvent_WorkflowExecutionCanceledEventAttributes:
		ev = newEvent(now, &historypb.ChildWorkflowExecutionCanceledEventAttributes{
			Details: a.WorkflowExecutionCanceledEventAttributes.GetDetails(), Namespace: ns, NamespaceId: nsID,
			WorkflowExecution: exec, WorkflowType: typ, InitiatedEventId: m.Initiated, StartedEventId: c.started,
		})
	case *historypb.HistoryEvent_WorkflowExecutionTimedOutEventAttributes:
		ev = newEvent(now, &historypb.ChildWorkflowExecutionTimedOutEventAttributes{
			Namespace: ns, NamespaceId: nsID, WorkflowExecution: exec, WorkflowType: typ,
			InitiatedEventId: m.Initiated, StartedEventId: c.started, RetryState: a.WorkflowExecutionTimedOutEventAttributes.GetRetryState(),
		})
	case *historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes:
		ev = newEvent(now, &historypb.ChildWorkflowExecutionTerminatedEventAttributes{
			Namespace: ns, NamespaceId: nsID, WorkflowExecution: exec, WorkflowType: typ,
			InitiatedEventId: m.Initiated, StartedEventId: c.started,
		})
	default:
		return nil
	}
	return ev
}

// applyChildEvent keeps the state of children and external requests up to
// date with a recorded event.
func (r *run) applyChildEvent(e *historypb.HistoryEvent) {
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_StartChildWorkflowExecutionInitiatedEventAttributes:
		r.children[e.EventId] = &childState{event: e, attrs: a.StartChildWorkflowExecutionInitiatedEventAttributes}
	case *historypb.HistoryEvent_ChildWorkflowExecutionStartedEventAttributes:
		at := a.ChildWorkflowExecutionStartedEventAttributes
		if c := r.children[at.GetInitiatedEventId()]; c != nil {
			c.transferred, c.started, c.runID = true, e.EventId, at.GetWorkflowExecution().GetRunId()
		}
	case *historypb.HistoryEvent_SignalExternalWorkflowExecutionInitiatedEventAttributes,
		*historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionInitiatedEventAttributes:
		r.externals[e.EventId] = &externalState{event: e}
	default:
		if id, ok := childClosedID(e); ok {
			delete(r.children, id)
		}
		if id, ok := externalDoneID(e); ok {
			delete(r.externals, id)
		}
	}
}

// childClosedID is the initiated event of a child's start failure or close.
func childClosedID(e *historypb.HistoryEvent) (int64, bool) {
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_StartChildWorkflowExecutionFailedEventAttributes:
		return a.StartChildWorkflowExecutionFailedEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ChildWorkflowExecutionCompletedEventAttributes:
		return a.ChildWorkflowExecutionCompletedEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ChildWorkflowExecutionFailedEventAttributes:
		return a.ChildWorkflowExecutionFailedEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ChildWorkflowExecutionCanceledEventAttributes:
		return a.ChildWorkflowExecutionCanceledEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ChildWorkflowExecutionTimedOutEventAttributes:
		return a.ChildWorkflowExecutionTimedOutEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ChildWorkflowExecutionTerminatedEventAttributes:
		return a.ChildWorkflowExecutionTerminatedEventAttributes.GetInitiatedEventId(), true
	}
	return 0, false
}

// externalDoneID is the initiated event of a signal's or a cancel request's
// outcome.
func externalDoneID(e *historypb.HistoryEvent) (int64, bool) {
	switch a := e.Attributes.(type) {
	case *historypb.HistoryEvent_ExternalWorkflowExecutionSignaledEventAttributes:
		return a.ExternalWorkflowExecutionSignaledEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_SignalExternalWorkflowExecutionFailedEventAttributes:
		return a.SignalExternalWorkflowExecutionFailedEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_ExternalWorkflowExecutionCancelRequestedEventAttributes:
		return a.ExternalWorkflowExecutionCancelRequestedEventAttributes.GetInitiatedEventId(), true
	case *historypb.HistoryEvent_RequestCancelExternalWorkflowExecutionFailedEventAttributes:
		return a.RequestCancelExternalWorkflowExecutionFailedEventAttributes.GetInitiatedEventId(), true
	}
	return 0, false
}

// linkChildren points the close events of children started in the same
// batch at their ChildWorkflowExecutionStarted events, whose IDs are given
// when the batch is.
func linkChildren(events []*historypb.HistoryEvent) {
	started := map[int64]int64{}
	for _, e := range events {
		if a := e.GetChildWorkflowExecutionStartedEventAttributes(); a != nil {
			started[a.GetInitiatedEventId()] = e.EventId
		}
	}
	if len(started) == 0 {
		return
	}
	for _, e := range events {
		switch a := e.Attributes.(type) {
		case *historypb.HistoryEvent_ChildWorkflowExecutionCompletedEventAttributes:
			if at := a.ChildWorkflowExecutionCompletedEventAttributes; at.StartedEventId == 0 {
				at.StartedEventId = started[at.GetInitiatedEventId()]
			}
		case *historypb.HistoryEvent_ChildWorkflowExecutionFailedEventAttributes:
			if at := a.ChildWorkflowExecutionFailedEventAttributes; at.StartedEventId == 0 {
				at.StartedEventId = started[at.GetInitiatedEventId()]
			}
		case *historypb.HistoryEvent_ChildWorkflowExecutionCanceledEventAttributes:
			if at := a.ChildWorkflowExecutionCanceledEventAttributes; at.StartedEventId == 0 {
				at.StartedEventId = started[at.GetInitiatedEventId()]
			}
		case *historypb.HistoryEvent_ChildWorkflowExecutionTimedOutEventAttributes:
			if at := a.ChildWorkflowExecutionTimedOutEventAttributes; at.StartedEventId == 0 {
				at.StartedEventId = started[at.GetInitiatedEventId()]
			}
		case *historypb.HistoryEvent_ChildWorkflowExecutionTerminatedEventAttributes:
			if at := a.ChildWorkflowExecutionTerminatedEventAttributes; at.StartedEventId == 0 {
				at.StartedEventId = started[at.GetInitiatedEventId()]
			}
		}
	}
}

// pendingChildren are the children a history started that it has not seen
// close, as DescribeWorkflowExecution lists them.
func pendingChildren(events []*historypb.HistoryEvent) []*workflowpb.PendingChildExecutionInfo {
	pending := map[int64]*workflowpb.PendingChildExecutionInfo{}
	var order []int64
	for _, e := range events {
		if a := e.GetStartChildWorkflowExecutionInitiatedEventAttributes(); a != nil {
			pending[e.EventId] = &workflowpb.PendingChildExecutionInfo{
				WorkflowId: a.GetWorkflowId(), WorkflowTypeName: a.GetWorkflowType().GetName(),
				InitiatedId: e.EventId, ParentClosePolicy: a.GetParentClosePolicy(),
			}
			order = append(order, e.EventId)
			continue
		}
		if a := e.GetChildWorkflowExecutionStartedEventAttributes(); a != nil {
			if p := pending[a.GetInitiatedEventId()]; p != nil {
				p.RunId = a.GetWorkflowExecution().GetRunId()
			}
			continue
		}
		if id, ok := childClosedID(e); ok {
			delete(pending, id)
		}
	}
	out := make([]*workflowpb.PendingChildExecutionInfo, 0, len(pending))
	for _, id := range order {
		if p := pending[id]; p != nil {
			out = append(out, p)
		}
	}
	return out
}

// badCommand is a command the server refuses: the task fails with cause,
// and with terminate the workflow is terminated too, as for a payload over
// a size limit (the server's workflowTaskCompletedHandler.failWorkflowTask
// and terminateWorkflow).
type badCommand struct {
	cause     enumspb.WorkflowTaskFailedCause
	msg       string
	terminate bool
	// drop: the server refuses the task with msg alone and records
	// nothing; the task stays started until it times out (an invalid
	// command sequence, a wrapped validator error).
	drop bool
	// answer is what a dropped refusal answers with; nil is
	// InvalidArgument msg. A namespace lookup failure answers NotFound,
	// as the server returns namespaceRegistry.GetNamespace's error, and a
	// wrapped validator error answers Unknown (serverAnswer).
	answer error
}

func (e *badCommand) Error() string { return e.msg }

// serverAnswer is what a worker hears for an error a Temporal server's
// history handler returns as it is: a service error keeps its code, and any
// other error crosses the history service's gRPC boundary as Unknown with
// its message (which the frontend then masks).
func serverAnswer(err error) error {
	if _, ok := err.(serviceerror.ServiceError); ok {
		return err
	}
	return status.Error(codes.Unknown, err.Error())
}

// taskAnswer is a refusal the worker hears as it is.
type taskAnswer struct{ err error }

func (a taskAnswer) Error() string { return a.err.Error() }

func badCommandf(cause enumspb.WorkflowTaskFailedCause, format string, a ...any) error {
	return &badCommand{cause: cause, msg: fmt.Sprintf(format, a...)}
}

// refusal is the server's message for a refused workflow task
// (workflowTaskFailedCause.Message): the cause, then the error.
func refusal(cause enumspb.WorkflowTaskFailedCause, err error) string {
	if err == nil {
		return cause.String()
	}
	return fmt.Sprintf("%v: %v", cause, err.Error())
}
