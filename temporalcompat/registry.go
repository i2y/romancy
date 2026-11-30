package temporalcompat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"

	"github.com/i2y/romancy/internal/storage"
)

// Workflow IDs and runs.
//
// One Temporal run is one romancy instance whose instance ID is the run ID.
// A workflow ID maps to its current run (the open one, or the last one)
// through a record in romancy's actor FS. Every change of an execution's
// state takes that record's row lock first, by rewriting it: a start, a
// signal, a cancel request, a terminate, and every recorded round. This is
// what a Temporal server does with an execution's mutable-state lock. A
// signal therefore lands before a round that closes the run (which then
// fails with UNHANDLED_COMMAND, and a new task delivers the signal) or
// after it (and is refused because the execution is closed); it is never
// accepted and then lost.
//
// Paths hash the namespace and the workflow ID: MySQL compares paths with
// the database's case-insensitive collation, Temporal IDs are
// case-sensitive, and a path has at most 512 bytes.

const fsOwner = "temporalcompat"

// runHistoryStats is the size and length of a run's history after its last
// recorded round.
type runHistoryStats struct {
	RunID string `json:"run_id"`
	Size  int64  `json:"size"`
	Count int64  `json:"count"`
}

// wfRecord is the record of a workflow ID.
type wfRecord struct {
	Namespace  string `json:"namespace"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`       // the current run
	FirstRunID string `json:"first_run_id"` // the first run of its chain
	Open       bool   `json:"open"`
	Status     string `json:"status"`               // of the current run
	RequestID  string `json:"request_id,omitempty"` // the start request that created the current run
	// Inbox is the ID of the last inbox message of the current run that a
	// recorded round took: a later one is not in the history yet.
	Inbox int64 `json:"inbox,omitempty"`
	// Children is set once the current run initiated a child workflow: a
	// terminate then leaves the parent close policy to the run's instance.
	Children bool `json:"children,omitempty"`
	// Schedule is the instance of the schedule that started the chain: the
	// chain's end wakes it (schedules.go).
	Schedule string `json:"schedule,omitempty"`
	// Signals is the number of signals the current run took: a Temporal
	// server's SignalCount, which MaximumSignalsPerExecution limits.
	Signals int64 `json:"signals,omitempty"`
	// Attached are the request IDs of the starts that the current run took
	// with OnConflictOptions.AttachRequestId (its
	// WorkflowExecutionOptionsUpdated events): a start with one of them is
	// deduplicated, as one with RequestID, as on a Temporal server (the
	// execution state's RequestIds).
	Attached []string `json:"attached,omitempty"`
	// Options is the inbox message ID of the last options update sent to
	// the current run (a WorkflowExecutionOptionsUpdated): a round tells
	// it (Round.Buffered).
	Options int64 `json:"options,omitempty"`
	// Stats is the size and length of run RunID's history after its last
	// recorded round (historyStats).
	Stats *runHistoryStats `json:"stats,omitempty"`
}

// runRecord is the visibility record of a run: what Describe and List read
// without the history.
type runRecord struct {
	Namespace        string          `json:"namespace"`
	WorkflowID       string          `json:"workflow_id"`
	RunID            string          `json:"run_id"`
	FirstRunID       string          `json:"first_run_id"`
	Type             string          `json:"type"`
	TaskQueue        string          `json:"task_queue"`
	Status           string          `json:"status"`
	StartTime        time.Time       `json:"start_time"`
	ExecutionTime    time.Time       `json:"execution_time"`
	CloseTime        *time.Time      `json:"close_time,omitempty"`
	HistoryLength    int64           `json:"history_length,omitempty"`
	SearchAttributes json.RawMessage `json:"search_attributes,omitempty"` // protojson SearchAttributes
	Memo             json.RawMessage `json:"memo,omitempty"`              // protojson Memo
	ParentWorkflowID string          `json:"parent_workflow_id,omitempty"`
	ParentRunID      string          `json:"parent_run_id,omitempty"`
	RootWorkflowID   string          `json:"root_workflow_id,omitempty"`
	RootRunID        string          `json:"root_run_id,omitempty"`
	// OriginalRunID is the OriginalExecutionRunId of the run's started
	// event: the run itself, or for a reset run the run its resets began
	// from (verifyChild).
	OriginalRunID string `json:"original_run_id,omitempty"`
	// ResetRunID is the run that the last reset of this run created.
	ResetRunID string `json:"reset_run_id,omitempty"`
	// ResetTerminated: a reset of this run terminated it (identity
	// history-resetter). Its close applies no parent close policy: the
	// reset run takes over the children, as a Temporal server skips the
	// policy for a run that the resetter terminated and that has a
	// ResetRunId (processCloseExecution). A reset of an older run
	// terminates the current run without either.
	ResetTerminated bool `json:"reset_terminated,omitempty"`
	// NewRunID is the run that this run's close started: continue-as-new,
	// a retry, the next cron run (updateStage).
	NewRunID string `json:"new_run_id,omitempty"`
}

// Status names, as Temporal's visibility spells them.
const (
	statusRunning        = "Running"
	statusCompleted      = "Completed"
	statusFailed         = "Failed"
	statusCanceled       = "Canceled"
	statusTerminated     = "Terminated"
	statusContinuedAsNew = "ContinuedAsNew"
	statusTimedOut       = "TimedOut"
)

var statusEnums = map[string]enumspb.WorkflowExecutionStatus{
	statusRunning:        enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
	statusCompleted:      enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
	statusFailed:         enumspb.WORKFLOW_EXECUTION_STATUS_FAILED,
	statusCanceled:       enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED,
	statusTerminated:     enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
	statusContinuedAsNew: enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW,
	statusTimedOut:       enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT,
}

// closeStatusName is the status a close event leaves.
func closeStatusName(t enumspb.EventType) string {
	switch t {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
		return statusCompleted
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
		return statusFailed
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED:
		return statusCanceled
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED:
		return statusTerminated
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return statusContinuedAsNew
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
		return statusTimedOut
	}
	return statusRunning
}

func nsKey(ns string) string {
	h := sha256.Sum256([]byte(ns))
	return hex.EncodeToString(h[:8])
}

func wfPath(ns, wfID string) string {
	h := sha256.Sum256([]byte(wfID))
	return "/temporal/" + nsKey(ns) + "/wf/" + hex.EncodeToString(h[:])
}

func runPrefix(ns string) string { return "/temporal/" + nsKey(ns) + "/run/" }

func runPath(ns, runID string) string { return runPrefix(ns) + runID }

// errRetryTx makes inTx run its function again in a new transaction.
var errRetryTx = errors.New("temporalcompat: retry the transaction")

// inTx runs fn in a new transaction and commits it. A write conflict
// (SQLite's busy snapshot, an FS version that moved) runs fn again from the
// start in a new transaction.
func (f *Frontend) inTx(ctx context.Context, fn func(tx context.Context) error) error {
	st := f.app.Storage()
	for attempt := 1; ; attempt++ {
		tx, err := st.BeginTransaction(ctx)
		if err != nil {
			return err
		}
		if err = fn(tx); err == nil {
			err = st.CommitTransaction(tx)
			if err == nil {
				return nil
			}
		} else {
			_ = st.RollbackTransaction(tx)
		}
		retry := storage.IsWriteConflict(err) || errors.Is(err, storage.ErrFSConflict) || errors.Is(err, errRetryTx)
		if !retry || attempt >= 50 || ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Duration(attempt) * time.Millisecond)
	}
}

// lockRecord reads the JSON record at path and takes its row lock by
// rewriting it. It returns nil when there is no record. version is the
// record's version after the rewrite: the next write of the transaction
// passes it.
func lockRecord[T any](tx context.Context, st storage.Storage, path string) (rec *T, version int64, err error) {
	for range 5 {
		obj, err := st.FSGet(tx, path)
		if err != nil {
			return nil, 0, err
		}
		if obj == nil {
			return nil, 0, nil
		}
		// A writer that held the row commits first and moves the version
		// (PostgreSQL, MySQL): read it again. SQLite answers a busy
		// snapshot instead, and inTx starts over.
		if err := st.FSPut(tx, path, obj.Data, fsOwner, obj.Version); err != nil {
			if errors.Is(err, storage.ErrFSConflict) {
				continue
			}
			return nil, 0, err
		}
		rec = new(T)
		if err := json.Unmarshal(obj.Data, rec); err != nil {
			return nil, 0, fmt.Errorf("decode %s: %w", path, err)
		}
		return rec, obj.Version + 1, nil
	}
	return nil, 0, errRetryTx
}

func readRecord[T any](ctx context.Context, st storage.Storage, path string) (*T, error) {
	obj, err := st.FSGet(ctx, path)
	if err != nil || obj == nil {
		return nil, err
	}
	rec := new(T)
	if err := json.Unmarshal(obj.Data, rec); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return rec, nil
}

func writeRecord(tx context.Context, st storage.Storage, path string, rec any, version int64) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return st.FSPut(tx, path, data, fsOwner, version)
}

// newRun is a run to create.
type newRun struct {
	in    StartInput
	attrs *historypb.WorkflowExecutionStartedEventAttributes
}

// createRun creates the romancy instance of a run, subscribes it to its
// inbox and writes its visibility record, in tx. A direct channel is a
// broadcast channel inside romancy: a subscription reads what is published
// after it, so the inbox is subscribed before anyone can signal the run.
// The run subscribes again when it starts, which keeps this cursor.
func createRun(tx context.Context, st storage.Storage, nr newRun) error {
	in := nr.in
	if in.TaskID == 0 {
		in.TaskID = nextTaskID() // after the events of the run it follows (record)
	}
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if err := st.CreateInstance(tx, &storage.WorkflowInstance{
		InstanceID: in.RunID, WorkflowName: WorkflowName(nr.attrs.GetTaskQueue().GetName()),
		Status: storage.StatusRunning, InputData: data, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		return err
	}
	if err := st.SubscribeToChannel(tx, in.RunID, inboxChannel(in.RunID), storage.ChannelModeBroadcast); err != nil {
		return err
	}
	rr := &runRecord{
		Namespace: in.Namespace, WorkflowID: in.WorkflowID, RunID: in.RunID,
		FirstRunID: nr.attrs.GetFirstExecutionRunId(), Type: nr.attrs.GetWorkflowType().GetName(),
		TaskQueue: nr.attrs.GetTaskQueue().GetName(), Status: statusRunning,
		StartTime: in.StartTime, ExecutionTime: in.StartTime.Add(nr.attrs.GetFirstWorkflowTaskBackoff().AsDuration()),
		ParentWorkflowID: nr.attrs.GetParentWorkflowExecution().GetWorkflowId(),
		ParentRunID:      nr.attrs.GetParentWorkflowExecution().GetRunId(),
		RootWorkflowID:   nr.attrs.GetRootWorkflowExecution().GetWorkflowId(),
		RootRunID:        nr.attrs.GetRootWorkflowExecution().GetRunId(),
		OriginalRunID:    nr.attrs.GetOriginalExecutionRunId(),
	}
	if sa := nr.attrs.GetSearchAttributes(); len(sa.GetIndexedFields()) > 0 {
		rr.SearchAttributes = pj(sa)
	}
	if m := nr.attrs.GetMemo(); len(m.GetFields()) > 0 {
		rr.Memo = pj(m)
	}
	return writeRecord(tx, st, runPath(in.Namespace, in.RunID), rr, 0)
}

// closeRun marks a run's visibility record closed, in tx; newRunID is the
// run the close started, if any.
func closeRun(tx context.Context, st storage.Storage, ns, runID, status string, at time.Time, historyLength int64, newRunID string) error {
	path := runPath(ns, runID)
	rr, version, err := lockRecord[runRecord](tx, st, path)
	if err != nil || rr == nil {
		return err
	}
	at = at.UTC()
	rr.Status, rr.CloseTime, rr.HistoryLength, rr.NewRunID = status, &at, historyLength, newRunID
	return writeRecord(tx, st, path, rr, version)
}

// upsertRunAttributes merges a round's search attribute and memo changes
// into the run's visibility record, in tx.
func upsertRunAttributes(tx context.Context, st storage.Storage, ns, runID string, events []*historypb.HistoryEvent) error {
	var sa, memo map[string]*commonpb.Payload
	for _, e := range events {
		if a := e.GetUpsertWorkflowSearchAttributesEventAttributes(); a != nil {
			if sa == nil {
				sa = map[string]*commonpb.Payload{}
			}
			for k, p := range a.GetSearchAttributes().GetIndexedFields() {
				sa[k] = p
			}
		}
		if a := e.GetWorkflowPropertiesModifiedEventAttributes(); a != nil {
			if memo == nil {
				memo = map[string]*commonpb.Payload{}
			}
			for k, p := range a.GetUpsertedMemo().GetFields() {
				memo[k] = p
			}
		}
	}
	if sa == nil && memo == nil {
		return nil
	}
	path := runPath(ns, runID)
	rr, version, err := lockRecord[runRecord](tx, st, path)
	if err != nil || rr == nil {
		return err
	}
	if sa != nil {
		cur := &commonpb.SearchAttributes{}
		if len(rr.SearchAttributes) > 0 {
			if err := decodeInto(rr.SearchAttributes, cur); err != nil {
				return err
			}
		}
		cur.IndexedFields = mergePayloads(cur.GetIndexedFields(), sa)
		rr.SearchAttributes = pj(cur)
	}
	if memo != nil {
		cur := &commonpb.Memo{}
		if len(rr.Memo) > 0 {
			if err := decodeInto(rr.Memo, cur); err != nil {
				return err
			}
		}
		cur.Fields = mergePayloads(cur.GetFields(), memo)
		rr.Memo = pj(cur)
	}
	return writeRecord(tx, st, path, rr, version)
}

// mergePayloads applies upserts to a payload map: an empty payload (or a
// JSON null) removes the key, as on a Temporal server.
func mergePayloads(dst, src map[string]*commonpb.Payload) map[string]*commonpb.Payload {
	if dst == nil {
		dst = map[string]*commonpb.Payload{}
	}
	for k, p := range src {
		// The server's payload.MergeMapOfPayload: a value whose data is
		// that of nil or of an empty list removes the key, whatever its
		// encoding (its isEqual compares the data only).
		if d := p.GetData(); len(d) == 0 || string(d) == "[]" {
			delete(dst, k)
			continue
		}
		dst[k] = p
	}
	return dst
}

// terminateRecord is the history row a terminate leaves.
type terminateRecord struct {
	// Events are the events the history has before the terminated event
	// that no round recorded, as the proto binary of a History: the round
	// in flight of the run's driver, which held still for the terminate
	// (hold.go).
	Events   []byte          `json:"events,omitempty"`
	Reason   string          `json:"reason"`
	Identity string          `json:"identity"`
	Details  json.RawMessage `json:"details,omitempty"`
	At       time.Time       `json:"at"`
	// TaskID is the terminated event's TaskId (nextTaskID).
	TaskID int64 `json:"task_id,omitempty"`
	// Links are the terminate request's links (linksJSON), which the
	// terminated event carries.
	Links json.RawMessage `json:"links,omitempty"`
}

// publishInbox puts a message into a run's inbox, in tx. Waking the run is
// the caller's, after the commit (wakeRun).
func publishInbox(tx context.Context, st storage.Storage, runID string, m InboxMessage) (msgID int64, err error) {
	data, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	return st.PublishToChannel(tx, inboxChannel(runID), data, nil)
}

// wakeRun makes a run see a new inbox message: a run that waits in this
// process looks at its inbox now, and a suspended run is resumed (romancy
// records the Receive and the resumption loop picks the instance up).
func (f *Frontend) wakeRun(ctx context.Context, runID string) {
	if f.beforeWake != nil {
		f.beforeWake(runID)
	}
	f.poke(runID)
	st := f.app.Storage()
	ch := inboxChannel(runID)
	subs, err := st.GetChannelSubscribersWaiting(ctx, ch)
	if err != nil {
		f.log.Warn("wake: list waiting subscribers", "run", runID, "error", err)
		return
	}
	for _, sub := range subs {
		if err := f.deliverOldest(ctx, sub.InstanceID, ch); err != nil {
			f.log.Warn("wake: deliver", "run", runID, "error", err)
		}
	}
	f.app.WakeResumption()
	f.awaitTallied(ctx, runID)
}

// deliverOldest hands a waiting run the oldest message of its inbox, which
// need not be the one that woke it. A later message delivered first would
// move the run's cursor past an earlier one whose own wake came too late,
// the run no longer waiting, and the run would never see the earlier one.
// The run's lock, taken before the inbox is read, keeps the run from taking
// messages in between: an earlier wake cannot deliver one it already took.
func (f *Frontend) deliverOldest(ctx context.Context, instanceID, ch string) error {
	st := f.app.Storage()
	lockID := storage.NewLockIdentity(f.app.WorkerID())
	return f.inTx(ctx, func(tx context.Context) error {
		if ok, err := st.TryAcquireLock(tx, instanceID, lockID, 300); err != nil || !ok {
			return err
		}
		pending, err := st.GetPendingChannelMessagesForInstance(tx, instanceID, ch)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			return st.ReleaseLock(tx, instanceID, lockID)
		}
		_, err = st.DeliverChannelMessageWithLock(tx, instanceID, ch, pending[0], lockID, 300)
		return err
	})
}
