package temporalcompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/storage"
)

// Workflow updates.
//
// UpdateWorkflowExecution admits an update: under the workflow ID's record
// lock, one transaction writes the update's record (stage admitted) and puts
// the request into the run's inbox. The run takes it with its other inbox
// messages and delivers it in the next workflow task as a protocol message.
// A task that has nothing else to deliver is speculative: when the worker
// only rejects, nothing is added to the history (the response tells the
// worker to drop the task's two events), as on a Temporal server. An
// acceptance and a response become WorkflowExecutionUpdateAccepted and
// WorkflowExecutionUpdateCompleted events at the place of their protocol
// message commands. The round that records the task also writes the
// records of the updates it accepted, completed or rejected, so the RPCs
// read an update's stage and outcome from its record.

// Stages of an update in its record.
const (
	updAdmitted  = "admitted"
	updAccepted  = "accepted"
	updCompleted = "completed"
	updRejected  = "rejected"
	// updAborted: the server aborted the update before it was accepted;
	// updRecord.Abort says why.
	updAborted = "aborted"
)

// Why the server aborted an update (updRecord.Abort), as the abort reasons
// of a Temporal server set the update's error (update.reasonStateMatrix).
// An update its run closed before accepting it needs no record of its own:
// its stage stays admitted, and the run's record says how the run closed
// (updateStage).
const (
	// abortTaskFailed: the server failed the workflow task that delivered
	// the update (AbortReasonWorkflowTaskFailed on an update in stateSent:
	// workflowTaskFailErr). The failure clears the server's update
	// registry, so the ID can be admitted again and a poll finds no update.
	abortTaskFailed = "workflow_task_failed"
	// abortClosed: the worker accepted the update after a command that
	// closed the workflow (Update.OnProtocolMessage once no event can be
	// added: AbortReasonWorkflowCompleted), also when the close starts a new
	// run.
	abortClosed = "workflow_closed"
)

// updRecord is an update of a run (updPath). The RPC that admits the
// update and the round that accepts, completes, rejects or aborts it write
// it, all under the workflow ID's record lock.
type updRecord struct {
	UpdateID string          `json:"update_id"`
	Stage    string          `json:"stage"`
	Outcome  json.RawMessage `json:"outcome,omitempty"` // protojson Outcome: completed or rejected
	Abort    string          `json:"abort,omitempty"`   // stage aborted: abortTaskFailed or abortClosed
	// Msg is the inbox message that admitted the update: the run takes no
	// other message of the update (takeUpdate). It is zero for an update
	// with no inbox message (a reset reapplied it, with an UpdateAdmitted
	// event).
	Msg int64 `json:"msg,omitempty"`
	// Size is what the update counts toward the payload of the updates in
	// flight (updateSize), from its admission.
	Size int `json:"size,omitempty"`
}

// gone reports whether a Temporal server's update registry no longer has
// the update: a rejection removes it, and a failed workflow task clears the
// registry. Its ID can be admitted again, and a poll does not find it.
func (ur *updRecord) gone() bool {
	return ur.Stage == updRejected || (ur.Stage == updAborted && ur.Abort == abortTaskFailed)
}

func updPath(ns, runID, updateID string) string {
	h := sha256.Sum256([]byte(updateID))
	return "/temporal/" + nsKey(ns) + "/upd/" + runID + "/" + hex.EncodeToString(h[:])
}

// updChange is what a round writes to an update's record.
type updChange struct {
	ID      string          `json:"id"`
	Stage   string          `json:"stage"` // accepted, completed, rejected or aborted
	Outcome json.RawMessage `json:"outcome,omitempty"`
	Abort   string          `json:"abort,omitempty"`
}

// writeUpdates writes a round's update changes in its transaction. A
// record keeps the inbox message that admitted the update.
func writeUpdates(tx context.Context, st storage.Storage, ns, runID string, changes []updChange) error {
	for _, c := range changes {
		path := updPath(ns, runID, c.ID)
		ur, version, err := readUpdate(tx, st, path)
		if err != nil {
			return err
		}
		rec := updRecord{UpdateID: c.ID, Stage: c.Stage, Outcome: c.Outcome, Abort: c.Abort}
		if ur != nil {
			rec.Msg = ur.Msg
		}
		if err := writeRecord(tx, st, path, rec, version); err != nil {
			return err
		}
	}
	return nil
}

// updAbortIn aborts updates in a transaction of their own, for a workflow
// task the server failed without recording a round: a later attempt whose
// completion it refused (taskFailedUpdates).
type updAbortIn struct {
	Namespace  string      `json:"namespace"`
	WorkflowID string      `json:"workflow_id"`
	RunID      string      `json:"run_id"`
	Updates    []updChange `json:"updates"`
}

// abortUpdates is the body of the update abort activity
// (Frontend.updAbortAct): under the workflow ID's record lock, as a round,
// it writes the records of the updates aborted.
func (f *Frontend) abortUpdates(ctx context.Context, in updAbortIn) (struct{}, error) {
	st := f.app.Storage()
	rec, _, err := lockRecord[wfRecord](ctx, st, wfPath(in.Namespace, in.WorkflowID))
	if err != nil {
		return struct{}{}, abortOn("abort updates", err)
	}
	if rec == nil || rec.RunID != in.RunID || !rec.Open {
		return struct{}{}, fmt.Errorf("run %s is no longer the open run of %s: %w", in.RunID, in.WorkflowID, romancy.ErrRunAborted)
	}
	return struct{}{}, abortOn("abort updates", writeUpdates(ctx, st, in.Namespace, in.RunID, in.Updates))
}

func updAbortID(round int, attempt int32) string {
	return fmt.Sprintf("updabort:%d:%d", round, attempt)
}

// updateLongPoll is how long an update RPC waits for its stage at most;
// then it reports the stage reached, and the SDK asks again (Temporal's
// long poll expiration interval).
const updateLongPoll = 20 * time.Second

// The outcome of an update accepted but not completed when its run
// closed, and the rejection of an update a completed task did not handle,
// as a Temporal server reports them.
func abortedUpdateOutcome() *updatepb.Outcome {
	return failureOutcome(&failurepb.Failure{
		Message: "Workflow Update failed because the Workflow completed before the Update completed.",
		Source:  "Server",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type: "AcceptedUpdateCompletedWorkflow", NonRetryable: true,
		}},
	})
}

// unprocessedUpdateOutcome is the server's unprocessedUpdateFailure, whose
// type a Temporal server spells "UnprocessedUpdategit".
func unprocessedUpdateOutcome() *updatepb.Outcome {
	return failureOutcome(&failurepb.Failure{
		Message: "Workflow Update is rejected because it wasn't processed by worker. Probably, Workflow Update is not supported by the worker.",
		Source:  "Server",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type: "UnprocessedUpdategit", NonRetryable: true,
		}},
	})
}

func failureOutcome(f *failurepb.Failure) *updatepb.Outcome {
	return &updatepb.Outcome{Value: &updatepb.Outcome_Failure{Failure: f}}
}

// errWorkflowCompleted is a Temporal server's ErrWorkflowCompleted.
func errWorkflowCompleted() error {
	return serviceerror.NewNotFound(msgWorkflowCompleted)
}

// abortedByCloseMessage is the NotFound of an update its run closed before
// accepting, as a Temporal server words it (AbortedByWorkflowClosingErr).
const abortedByCloseMessage = "workflow update was aborted by closing workflow"

func errUpdateNotFound(id string) error {
	return serviceerror.NewNotFoundf("update %q not found", id)
}

// abortError is the error of an update the server aborted, as a Temporal
// server's abort reasons set it: workflowTaskFailErr for a workflow task it
// failed, AbortedByWorkflowClosingErr for a close.
func abortError(reason string) error {
	if reason == abortTaskFailed {
		return serviceerror.NewWorkflowNotReady("Unable to perform workflow execution update due to unexpected workflow task failure.")
	}
	return serviceerror.NewNotFound(abortedByCloseMessage)
}

// updNotifier wakes the update RPCs of this process that wait for a stage
// when a round of this process changed an update or closed a run. They see
// the changes of other processes at their next poll.
type updNotifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func (n *updNotifier) changed() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

func (n *updNotifier) notify() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}

// --- RPCs ------------------------------------------------------------------------

func (s *service) UpdateWorkflowExecution(ctx context.Context, req *workflowservice.UpdateWorkflowExecutionRequest) (*workflowservice.UpdateWorkflowExecutionResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	req = proto.Clone(req).(*workflowservice.UpdateWorkflowExecutionRequest)
	if err := validateUpdate(req); err != nil {
		return nil, err
	}
	exec, id := req.GetWorkflowExecution(), req.GetRequest().GetMeta().GetUpdateId()
	runID, err := f.admitUpdate(ctx, req)
	if err != nil {
		return nil, err
	}
	stage, outcome, err := f.waitUpdate(ctx, runID, id, req.GetWaitPolicy().GetLifecycleStage())
	if err != nil {
		return nil, err
	}
	return &workflowservice.UpdateWorkflowExecutionResponse{
		UpdateRef: &updatepb.UpdateRef{
			WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: exec.GetWorkflowId(), RunId: runID}, UpdateId: id,
		},
		Outcome: outcome, Stage: stage,
	}, nil
}

func (s *service) PollWorkflowExecutionUpdate(ctx context.Context, req *workflowservice.PollWorkflowExecutionUpdateRequest) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
	f := s.f
	if err := f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	ref := req.GetUpdateRef()
	exec, id := ref.GetWorkflowExecution(), ref.GetUpdateId()
	if exec.GetWorkflowId() == "" || id == "" {
		return nil, serviceerror.NewInvalidArgument("UpdateRef needs a workflow ID and an update ID.")
	}
	st := f.app.Storage()
	runID := exec.GetRunId()
	if runID == "" {
		rec, err := readRecord[wfRecord](ctx, st, wfPath(f.opts.Namespace, exec.GetWorkflowId()))
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return nil, errWorkflowNotFound(exec.GetWorkflowId(), "")
		}
		runID = rec.RunID
	}
	// A rejected update leaves nothing behind on a Temporal server, nor
	// does one a failed workflow task aborted: polling it finds no update.
	ur, err := readRecord[updRecord](ctx, st, updPath(f.opts.Namespace, runID, id))
	if err != nil {
		return nil, err
	}
	if ur == nil || ur.gone() {
		return nil, errUpdateNotFound(id)
	}
	stage, outcome, err := f.waitUpdate(ctx, runID, id, req.GetWaitPolicy().GetLifecycleStage())
	if err != nil {
		return nil, err
	}
	return &workflowservice.PollWorkflowExecutionUpdateResponse{
		Outcome: outcome, Stage: stage,
		UpdateRef: &updatepb.UpdateRef{
			WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: exec.GetWorkflowId(), RunId: runID}, UpdateId: id,
		},
	}, nil
}

// admitUpdate admits an update into the run the request names (the
// current one when it names none) and returns that run. An update ID the run
// has seen is not admitted again, unless the update is gone from the
// server's registry (a rejection, or the abort of a failed workflow task),
// so that the ID can be used again.
func (f *Frontend) admitUpdate(ctx context.Context, req *workflowservice.UpdateWorkflowExecutionRequest) (string, error) {
	exec, upd := req.GetWorkflowExecution(), req.GetRequest()
	id, ns := upd.GetMeta().GetUpdateId(), f.opts.Namespace
	st := f.app.Storage()
	var runID string
	var sent *sentMessage
	err := f.inTx(ctx, func(tx context.Context) error {
		sent = nil
		rec, _, err := lockRecord[wfRecord](tx, st, wfPath(ns, exec.GetWorkflowId()))
		if err != nil {
			return err
		}
		if rec == nil {
			return errWorkflowNotFound(exec.GetWorkflowId(), exec.GetRunId())
		}
		if first := req.GetFirstExecutionRunId(); first != "" && first != rec.FirstRunID {
			return serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and first execution run ID %q", exec.GetWorkflowId(), first)
		}
		runID = cmp.Or(exec.GetRunId(), rec.RunID)
		ur, version, err := readUpdate(tx, st, updPath(ns, runID, id))
		if err != nil {
			return err
		}
		if runID == rec.RunID && rec.Open {
			// As on a Temporal server, before it looks for the update.
			if err := f.updateBlocked(runID); err != nil {
				return err
			}
		}
		if ur != nil && !ur.gone() {
			return nil // admitted before: wait for it
		}
		if runID != rec.RunID || !rec.Open {
			rr, err := readRecord[runRecord](tx, st, runPath(ns, runID))
			if err != nil {
				return err
			}
			if rr == nil || rr.WorkflowID != exec.GetWorkflowId() {
				return serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", exec.GetWorkflowId(), runID)
			}
			return errWorkflowCompleted()
		}
		if err := f.checkUpdateLimits(tx, ns, runID, upd); err != nil {
			return err
		}
		sent, err = admitIn(tx, st, ns, runID, upd, version)
		return err
	})
	if err != nil {
		return "", err
	}
	if sent != nil {
		f.wakeRun(ctx, sent.runID, sent.id, sent.data)
	}
	return runID, nil
}

// updateLimits are the update options in force, 0 for a limit that is
// off.
type updateLimits struct {
	inFlight, total, payload int
	// suggestAt is how many updates in flight and completed make a run's
	// workflow tasks suggest continue-as-new (a Temporal server's
	// registry.maxTotalSuggestContinueAsNew); 0 is never.
	suggestAt int
}

func (f *Frontend) updateLimits() updateLimits {
	l := updateLimits{
		inFlight: max(int(f.maxInFlightUpdates.Load()), 0),
		total:    max(int(f.maxTotalUpdates.Load()), 0),
		payload:  max(int(f.maxUpdatePayloads.Load()), 0),
	}
	if share := math.Float64frombits(f.suggestUpdatesShare.Load()); l.total > 0 && share > 0 {
		l.suggestAt = int(math.Ceil(float64(l.total) * share))
	}
	return l
}

// errTotalUpdates is a Temporal server's refusal of an update over
// MaxTotalUpdates (registry.checkTotalLimit).
func errTotalUpdates(maxTotal int) error {
	return serviceerror.NewFailedPrecondition(fmt.Sprintf("The limit on the total number of distinct updates in this workflow has been reached (%v). "+
		"Make sure any duplicate updates share an Update ID so the server can deduplicate them, and consider rejecting updates that you aren't going to process", maxTotal))
}

// updateSize is what an admitted update counts toward the payload of a
// run's updates in flight, as a Temporal server's registry.GetSize counts
// it: its ID, as the registry's key and in the update, and its request in
// an Any.
func updateSize(upd *updatepb.Request) int {
	a, err := anypb.New(upd)
	if err != nil {
		return 2*len(upd.GetMeta().GetUpdateId()) + proto.Size(upd)
	}
	return 2*len(upd.GetMeta().GetUpdateId()) + proto.Size(a)
}

// checkUpdateLimits is a Temporal server's check of a new update upd: the
// registry's (checkLimits) for a run that takes at most MaxInFlightUpdates
// admitted or accepted, and at most MaxTotalUpdates with the completed
// ones, then the update's (Admit) for MaxInFlightUpdatePayloads. Rejected
// updates do not count, nor do those a failed workflow task aborted.
func (f *Frontend) checkUpdateLimits(tx context.Context, ns, runID string, upd *updatepb.Request) error {
	l := f.updateLimits()
	if l.inFlight == 0 && l.total == 0 && l.payload == 0 {
		return nil
	}
	objs, err := f.app.Storage().FSListData(tx, "/temporal/"+nsKey(ns)+"/upd/"+runID+"/")
	if err != nil {
		return err
	}
	inFlight, completed, size := 0, 0, 0
	for _, o := range objs {
		var ur updRecord
		if json.Unmarshal(o.Data, &ur) != nil {
			continue
		}
		switch ur.Stage {
		case updAdmitted, updAccepted:
			inFlight++
			size += ur.Size
		case updCompleted:
			completed++
		}
	}
	if l.inFlight > 0 && inFlight >= l.inFlight {
		return &serviceerror.ResourceExhausted{
			Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT, Scope: enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
			Message: fmt.Sprintf("limit on number of concurrent in-flight updates has been reached (%v)", l.inFlight),
		}
	}
	if l.total > 0 && inFlight+completed >= l.total {
		return errTotalUpdates(l.total)
	}
	// The new update is in the registry, with its ID and no request, when
	// Admit checks its request's size.
	if l.payload > 0 && size+2*len(upd.GetMeta().GetUpdateId())+proto.Size(upd) >= l.payload {
		return &serviceerror.ResourceExhausted{
			Cause: enumspb.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT, Scope: enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
			Message: fmt.Sprintf("limit on total payload size of in-flight updates has been reached (%v bytes)", l.payload),
		}
	}
	return nil
}

// readUpdate reads an update's record and its version (0 when there is
// none).
func readUpdate(ctx context.Context, st storage.Storage, path string) (*updRecord, int64, error) {
	obj, err := st.FSGet(ctx, path)
	if err != nil || obj == nil {
		return nil, 0, err
	}
	ur := &updRecord{}
	if err := json.Unmarshal(obj.Data, ur); err != nil {
		return nil, 0, fmt.Errorf("decode %s: %w", path, err)
	}
	return ur, obj.Version, nil
}

// admitIn admits an update into a run in tx: it puts the request into the
// run's inbox and writes the update's record (stage admitted, naming the
// inbox message; version is the record's, 0 for a new one). Waking the run
// is the caller's, after the commit.
func admitIn(tx context.Context, st storage.Storage, ns, runID string, upd *updatepb.Request, version int64) (*sentMessage, error) {
	id := upd.GetMeta().GetUpdateId()
	msgID, data, err := publishInbox(tx, st, runID, InboxMessage{Kind: "update", Update: pj(upd)})
	if err != nil {
		return nil, err
	}
	if err := writeRecord(tx, st, updPath(ns, runID, id), updRecord{UpdateID: id, Stage: updAdmitted, Msg: msgID, Size: updateSize(upd)}, version); err != nil {
		return nil, err
	}
	return &sentMessage{runID: runID, id: msgID, data: data}, nil
}

// validateUpdate checks an update request as a Temporal server's frontend
// does (prepareUpdateWorkflowRequest), and fills in what it fills in: an
// update ID, and the wait stage COMPLETED for one the request leaves
// unspecified (enums.SetDefaultUpdateWorkflowExecutionLifecycleStage).
func validateUpdate(req *workflowservice.UpdateWorkflowExecutionRequest) error {
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return err
	}
	if req.GetRequest().GetMeta() == nil {
		return serviceerror.NewInvalidArgument("Update meta is not set on request.")
	}
	if meta := req.GetRequest().GetMeta(); meta.GetUpdateId() == "" {
		meta.UpdateId = uuid.NewString()
	}
	switch {
	case req.GetRequest().GetInput() == nil:
		return serviceerror.NewInvalidArgument("Update input is not set on request.")
	case req.GetRequest().GetInput().GetName() == "":
		return serviceerror.NewInvalidArgument("Update name is not set on request.")
	}
	if req.WaitPolicy == nil {
		req.WaitPolicy = &updatepb.WaitPolicy{}
	}
	switch req.WaitPolicy.GetLifecycleStage() {
	case enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_UNSPECIFIED:
		req.WaitPolicy.LifecycleStage = enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED
	case enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED:
		return serviceerror.NewPermissionDenied("UpdateWorkflowExecution issued asynchronously and waiting on update admitted is not supported.", "")
	}
	return nil
}

// waitUpdate waits until the update reaches stage want, or for the long
// poll, and reports the stage it reached, with the outcome once it is
// completed. An update that its run can no longer complete has the error
// the server aborted it with (updateStage), or is completed with a failure
// (the run closed after accepting it). As the server's
// Update.WaitLifecycleStage, a caller whose deadline comes before the long
// poll's end hears its context's error, not the stage reached.
func (f *Frontend) waitUpdate(ctx context.Context, runID, id string, want enumspb.UpdateWorkflowExecutionLifecycleStage) (enumspb.UpdateWorkflowExecutionLifecycleStage, *updatepb.Outcome, error) {
	stop := time.NewTimer(updateLongPoll)
	defer stop.Stop()
	tick := time.NewTicker(f.opts.PollInterval)
	defer tick.Stop()
	for timedOut := false; ; {
		changed := f.upd.changed() // before reading: a change after the read wakes the wait
		stage, outcome, err := f.updateStage(ctx, runID, id)
		if err != nil {
			return 0, nil, err
		}
		if stage == enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED || stage >= want || timedOut {
			return stage, outcome, nil
		}
		select {
		case <-changed:
		case <-tick.C:
		case <-stop.C:
			timedOut = true
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	}
}

// updateStage reads where an update stands. It reads the run's record
// before the update's: a round that closes the run writes both, so an update
// read after a closed run is in its final state. An update the run had not
// accepted when it closed is aborted as a Temporal server aborts it then
// (RespondWorkflowTaskCompleted, the timer queue's run timeout, a
// terminate): with ErrWorkflowClosing when the close started a new run
// (AbortReasonWorkflowContinuing), which the client retries and which
// lands on the new run, and with AbortedByWorkflowClosingErr otherwise
// (AbortReasonWorkflowCompleted).
func (f *Frontend) updateStage(ctx context.Context, runID, id string) (enumspb.UpdateWorkflowExecutionLifecycleStage, *updatepb.Outcome, error) {
	st, ns := f.app.Storage(), f.opts.Namespace
	rr, err := readRecord[runRecord](ctx, st, runPath(ns, runID))
	if err != nil {
		return 0, nil, err
	}
	ur, err := readRecord[updRecord](ctx, st, updPath(ns, runID, id))
	if err != nil {
		return 0, nil, err
	}
	if rr == nil || ur == nil {
		return 0, nil, errUpdateNotFound(id)
	}
	switch ur.Stage {
	case updCompleted, updRejected:
		outcome := &updatepb.Outcome{}
		if err := decodeInto(ur.Outcome, outcome); err != nil {
			return 0, nil, err
		}
		return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED, outcome, nil
	case updAborted:
		return 0, nil, abortError(ur.Abort)
	case updAccepted:
		if rr.Status != statusRunning {
			return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED, abortedUpdateOutcome(), nil
		}
		return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED, nil, nil
	}
	if rr.Status != statusRunning {
		if rr.NewRunID != "" {
			return 0, nil, errWorkflowClosing()
		}
		return 0, nil, serviceerror.NewNotFound(abortedByCloseMessage)
	}
	return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED, nil, nil
}

// --- the run's side ------------------------------------------------------------------

// updState is an update the run has taken from its inbox and not completed.
type updState struct {
	req      *updatepb.Request
	accepted int64 // the WorkflowExecutionUpdateAccepted event; 0 until accepted
	// durable: a WorkflowExecutionUpdateAdmitted event admitted the update
	// (a reset reapplied it), whose accepted event then carries no request,
	// as on a Temporal server.
	durable bool
	// sent: a worker took a workflow task that delivers the update (the
	// server's stateSent, Update.Send). A completed task that leaves a sent
	// update alone rejects it, and a task the server fails aborts it; an
	// update admitted while a worker had the task waits for the next one.
	sent bool
}

// takeUpdate takes an update request from the inbox: the next task
// delivers it. An inbox message that is not the admission its record names
// is skipped, and so is one whose update was aborted: a replay of the run
// does not bring back an update a failed workflow task aborted, whose ID
// may have been admitted again since.
func (r *run) takeUpdate(m InboxMessage) error {
	req := &updatepb.Request{}
	if err := decodeInto(m.Update, req); err != nil {
		r.log.Warn("inbox: an update request that does not decode", "error", err)
		return nil
	}
	id := req.GetMeta().GetUpdateId()
	if _, ok := r.updates[id]; ok {
		return nil
	}
	ur, err := readRecord[updRecord](r.ctx.Context(), r.s, updPath(r.ns, r.runID, id))
	if err != nil {
		return fmt.Errorf("read update %s: %v: %w", id, err, romancy.ErrRunAborted)
	}
	if ur != nil && ((ur.Msg != 0 && ur.Msg != m.seq) || ur.Stage == updAborted) {
		return nil
	}
	r.updates[id] = &updState{req: req}
	r.admitted = append(r.admitted, id)
	return nil
}

// markSent marks the updates of a task a worker took sent: the requests
// the task carries, and those whose UpdateAdmitted events it hands out.
func (r *run) markSent(msgs []*protocolpb.Message) {
	for _, m := range msgs {
		if u := r.updates[m.GetProtocolInstanceId()]; u != nil {
			u.sent = true
		}
	}
	for _, id := range r.admitted {
		if u := r.updates[id]; u.durable {
			u.sent = true
		}
	}
}

// taskFailedUpdates is what a workflow task the server fails does to
// updates, as the server's RespondWorkflowTaskCompleted aborts its update
// registry (AbortReasonWorkflowTaskFailed) and then clears it: an update
// the task delivered and the worker had not accepted before it is aborted
// with workflowTaskFailErr, and the run forgets it. An update admitted
// while a worker had the task stays: the server aborts it with a retryable
// error (registryClearedErr) that its frontend retries, which admits it
// again, and the next task delivers it. So does an update an UpdateAdmitted
// event admitted, which the cleared registry gets back from the run's
// state. A worker's RespondWorkflowTaskFailed and a task timeout abort
// nothing: the next attempt delivers the updates again.
func (r *run) taskFailedUpdates() *roundUpdates {
	u := &roundUpdates{}
	for _, id := range r.admitted {
		if s := r.updates[id]; s.sent && !s.durable {
			u.aborted = append(u.aborted, id)
			u.changes = append(u.changes, updChange{ID: id, Stage: updAborted, Abort: abortTaskFailed})
		}
	}
	return u
}

// abortApart writes the aborts of a task the server failed that records no
// round (taskFailedUpdates), in the update abort activity.
func (r *run) abortApart(u *roundUpdates) error {
	if len(u.changes) == 0 {
		return nil
	}
	if _, err := r.f.updAbortAct.Execute(r.ctx, updAbortIn{Namespace: r.ns, WorkflowID: r.wfID, RunID: r.runID, Updates: u.changes},
		romancy.WithActivityID(updAbortID(r.k+1, r.wtAttempt))); err != nil {
		return err
	}
	r.rejectUpdates(u.aborted)
	r.answered()
	r.f.upd.notify()
	return nil
}

// rejectUpdates forgets updates a task rejected or aborted.
func (r *run) rejectUpdates(ids []string) {
	for _, id := range ids {
		delete(r.updates, id)
		r.admitted = slices.DeleteFunc(r.admitted, func(x string) bool { return x == id })
	}
}

// applyUpdateEvent keeps track of the updates a recorded event accepts or
// completes.
func (r *run) applyUpdateEvent(e *historypb.HistoryEvent) {
	if a := e.GetWorkflowExecutionUpdateAdmittedEventAttributes(); a != nil {
		// The next task delivers it, as an update taken from the inbox.
		id := a.GetRequest().GetMeta().GetUpdateId()
		if _, ok := r.updates[id]; !ok {
			r.updates[id] = &updState{req: a.GetRequest(), durable: true}
			r.admitted = append(r.admitted, id)
		}
	}
	if a := e.GetWorkflowExecutionUpdateAcceptedEventAttributes(); a != nil {
		id := a.GetProtocolInstanceId()
		u := r.updates[id]
		if u == nil {
			u = &updState{req: a.GetAcceptedRequest()}
			r.updates[id] = u
		}
		u.accepted = e.GetEventId()
		r.admitted = slices.DeleteFunc(r.admitted, func(x string) bool { return x == id })
	}
	if a := e.GetWorkflowExecutionUpdateCompletedEventAttributes(); a != nil {
		delete(r.updates, a.GetMeta().GetUpdateId())
		r.completedUpdates[a.GetMeta().GetUpdateId()] = true
	}
}

// updateMessages are the requests a workflow task delivers: the updates
// taken and neither accepted nor rejected yet, sequenced after the event
// before the task's started event, as on a Temporal server. As the
// server's Registry.Send, the task that a heartbeat's completion returns
// (inline, after a completion with ForceCreateNewWorkflowTask) does not
// deliver again an update an earlier task delivered (newOnly).
func (r *run) updateMessages(startedID int64, newOnly bool) ([]*protocolpb.Message, error) {
	msgs := make([]*protocolpb.Message, 0, len(r.admitted))
	for _, id := range r.admitted {
		if r.updates[id].durable {
			// Its UpdateAdmitted event carries it to the worker, as on a
			// Temporal server (Update.Send).
			continue
		}
		if newOnly && r.updates[id].sent {
			continue
		}
		body, err := anypb.New(r.updates[id].req)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, &protocolpb.Message{
			Id: id + "/request", ProtocolInstanceId: id,
			SequencingId: &protocolpb.Message_EventId{EventId: startedID - 1},
			Body:         body,
		})
	}
	return msgs, nil
}

// roundUpdates is what a completed task did to updates, or what a task the
// server failed does to them (taskFailedUpdates).
type roundUpdates struct {
	changes  []updChange
	rejected []string
	aborted  []string // forgotten as rejected ones, with no Round.Rejected entry
}

// taskMessages handles the protocol messages of a completed workflow task:
// a message a command names when the command comes, the others after the
// commands, as on a Temporal server.
type taskMessages struct {
	r         *run
	msgs      []*protocolpb.Message
	taken     []bool           // by message, as the server's IndexedTakeList
	handled   map[string]bool  // updates accepted, rejected or aborted in the task
	accepted  map[string]int64 // updates accepted in the task: their event
	completed map[string]bool
	rejected  map[string]bool
	aborted   map[string]bool // by a message after the close (abortClosed)
	// resurrected are the updates the task's messages brought back
	// (TryResurrect), until the round records them.
	resurrected map[string]*updState
	out         roundUpdates
}

func (r *run) taskMessages(msgs []*protocolpb.Message) *taskMessages {
	return &taskMessages{
		r: r, msgs: msgs, taken: make([]bool, len(msgs)),
		handled: map[string]bool{}, accepted: map[string]int64{}, completed: map[string]bool{},
		rejected: map[string]bool{}, aborted: map[string]bool{}, resurrected: map[string]*updState{},
	}
}

const badUpdateMessage = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_UPDATE_WORKFLOW_EXECUTION_MESSAGE

// command handles the message a protocol message command names: as the
// server's IndexedTakeList.Take, the first message with that ID, which an
// earlier command may have taken already when two messages have it.
func (t *taskMessages) command(msgID string, add func(proto.Message) *historypb.HistoryEvent) error {
	i := slices.IndexFunc(t.msgs, func(m *protocolpb.Message) bool { return m.GetId() == msgID })
	if i < 0 || t.taken[i] {
		return badCommandf(badUpdateMessage, "ProtocolMessageCommand referenced absent message ID %s", msgID)
	}
	t.taken[i] = true
	return t.message(t.msgs[i], false, add)
}

// rest handles the messages no command named, after the commands, as the
// server's handleCommands does. After a command that closed the run only
// rejections are taken: nothing follows the close event (message).
// heartbeat: the completion asks for a new task (ForceCreateNewWorkflowTask).
func (t *taskMessages) rest(closing, heartbeat bool, add func(proto.Message) *historypb.HistoryEvent) error {
	for i, m := range t.msgs {
		if t.taken[i] {
			continue
		}
		t.taken[i] = true
		if err := t.message(m, closing, add); err != nil {
			return err
		}
	}
	if closing || heartbeat {
		// As the server's rejectUnprocessedUpdates: a task that closed the
		// workflow may leave updates alone, as the close aborts them, and so
		// may a heartbeat, after which they wait for a later task.
		return nil
	}
	// The server rejects the updates the task delivered that the worker
	// left alone (Registry.RejectUnprocessed, of the updates in stateSent).
	for _, id := range t.r.admitted {
		if t.r.updates[id].sent && !t.handled[id] {
			t.reject(id, unprocessedUpdateOutcome())
		}
	}
	return nil
}

// Update states, as a Temporal server's update state machine names them
// (state.String), that the messages of a task find (taskMessages.state).
const (
	stAdmitted               = "Admitted"
	stSent                   = "Sent"
	stProvisionallyAccepted  = "ProvisionallyAccepted"
	stAccepted               = "Accepted"
	stProvisionallyCompleted = "ProvisionallyCompleted"
	stCompleted              = "Completed"
	stProvisionallyAborted   = "ProvisionallyAborted"
)

// state is the state of an update in the server's registry as the task's
// messages so far left it; "" when the registry does not have it
// (Registry.Find): an update the run never took or that a rejection or an
// abort removed. An update the run completed stays: the server finds it in
// the run's state.
func (t *taskMessages) state(id string) string {
	switch {
	case t.aborted[id]:
		return stProvisionallyAborted
	case t.completed[id] || t.rejected[id]:
		return stProvisionallyCompleted
	case t.accepted[id] != 0:
		return stProvisionallyAccepted
	case t.resurrected[id] != nil:
		return stAdmitted
	}
	u := t.r.updates[id]
	switch {
	case u == nil && t.r.completedUpdates[id]:
		return stCompleted
	case u == nil:
		return ""
	case u.accepted != 0:
		return stAccepted
	case u.sent:
		return stSent
	}
	return stAdmitted
}

// update is the run's state of an update the task's messages found.
func (t *taskMessages) update(id string) *updState {
	if u := t.resurrected[id]; u != nil {
		return u
	}
	return t.r.updates[id]
}

// message handles one protocol message of the task, as the server's
// handleMessage and Update.OnProtocolMessage do. closed: a command before
// it closed the run, so that no event can be added: a message other than a
// rejection aborts its update (abortClosed).
func (t *taskMessages) message(m *protocolpb.Message, closed bool, add func(proto.Message) *historypb.HistoryEvent) error {
	// As the server's handleMessage: protocol.Identify first. Its errors
	// come back as InvalidArgument without failing the task: the server
	// returns them from handleCommands as they are.
	protoType, name, err := identifyProtocolMessage(m)
	if err != nil {
		return &badCommand{drop: true, msg: err.Error()}
	}
	o := &t.r.f.opts
	if t.r.f.checkBlobSize(proto.Size(m.GetBody()), o.BlobSizeLimitWarn, o.BlobSizeLimitError, name, t.r.wfID, t.r.runID) != nil {
		return &badCommand{cause: badUpdateMessage, msg: fmt.Sprintf("Message type %v exceeds size limit.", name), terminate: true}
	}
	if protoType != "temporal.api.update.v1" { // the server's update.ProtocolV1
		return badCommandf(badUpdateMessage, "unsupported protocol type %s", protoType)
	}
	id := m.GetProtocolInstanceId()
	st := t.state(id)
	if st == "" {
		// As the server's Registry.TryResurrect, first: its error is no
		// InvalidArgument, so the worker hears it as it is
		// (failWorkflowTaskOnInvalidArgument).
		if l := t.r.f.updateLimits(); l.total > 0 && len(t.r.updates)+len(t.resurrected)+len(t.r.completedUpdates) >= l.total {
			err := errTotalUpdates(l.total)
			return &badCommand{msg: err.Error(), drop: true, answer: err}
		}
	}
	// As the server's TryResurrect and Update.OnProtocolMessage, which both
	// word it so.
	body, err := m.GetBody().UnmarshalNew()
	if err != nil {
		return badCommandf(badUpdateMessage, "unable to unmarshal request: %v", err)
	}
	if st == "" {
		// As the server's Registry.TryResurrect: an acceptance or a
		// rejection that carries the request brings back, as admitted, an
		// update the server does not have (its registry was cleared after
		// it sent the update).
		var req *updatepb.Request
		switch b := body.(type) {
		case *updatepb.Acceptance:
			req = b.GetAcceptedRequest()
		case *updatepb.Rejection:
			req = b.GetRejectedRequest()
		}
		if req == nil {
			return t.unknown(id)
		}
		t.resurrected[id], st = &updState{req: req}, stAdmitted
	}
	if _, rejection := body.(*updatepb.Rejection); closed && !rejection {
		t.abortClosed(id, st)
		return nil
	}
	switch b := body.(type) {
	case *updatepb.Acceptance:
		if st != stAdmitted && st != stSent {
			return t.invalidTransition(id, b, st)
		}
		// As the server's onAcceptanceMsg (validateAcceptanceMsg): the event
		// names the request message the server sent and carries the request
		// it admitted, which an UpdateAdmitted event carries instead when
		// there is one.
		switch {
		case b.GetAcceptedRequestSequencingEventId() == 0:
			return badCommandf(badUpdateMessage, "invalid %T: accepted_request_sequencing_event_id is not set", b)
		case b.GetAcceptedRequestMessageId() == "":
			return badCommandf(badUpdateMessage, "invalid %T: accepted_request_message_id is not set", b)
		}
		u := t.update(id)
		req := u.req
		if u.durable {
			req = nil
		}
		e := add(&historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			ProtocolInstanceId: id, AcceptedRequestMessageId: id + "/request",
			AcceptedRequestSequencingEventId: b.GetAcceptedRequestSequencingEventId(), AcceptedRequest: req,
		})
		t.handled[id], t.accepted[id] = true, e.GetEventId()
		t.change(id, updAccepted, nil)
	case *updatepb.Rejection:
		if st != stAdmitted && st != stSent {
			return t.invalidTransition(id, b, st)
		}
		t.reject(id, failureOutcome(b.GetFailure()))
	case *updatepb.Response:
		if st != stProvisionallyAccepted && st != stAccepted {
			return t.invalidTransition(id, b, st)
		}
		acceptedID := t.accepted[id]
		if acceptedID == 0 {
			acceptedID = t.r.updates[id].accepted
		}
		// As the server's validateResponseMsg.
		switch {
		case b.GetMeta() == nil:
			return badCommandf(badUpdateMessage, "invalid %T: meta is not set", b)
		case b.GetMeta().GetUpdateId() == "":
			return badCommandf(badUpdateMessage, "invalid %T: meta.update_id is not set", b)
		case b.GetMeta().GetUpdateId() != id:
			return badCommandf(badUpdateMessage, "invalid %T: meta.update_id != %v", b, id)
		case b.GetOutcome() == nil:
			return badCommandf(badUpdateMessage, "invalid %T: outcome is not set", b)
		}
		add(&historypb.WorkflowExecutionUpdateCompletedEventAttributes{
			Meta: b.GetMeta(), AcceptedEventId: acceptedID, Outcome: b.GetOutcome(),
		})
		t.completed[id] = true
		t.change(id, updCompleted, b.GetOutcome())
	default:
		return badCommandf(badUpdateMessage, "Message type %T not supported", body)
	}
	return nil
}

// abortClosed aborts the update a message names after the close, as the
// server's Update.abort with AbortReasonWorkflowCompleted does in the
// update's state st (reasonStateMatrix): one the run had not accepted
// gets AbortedByWorkflowClosingErr, also when the close starts a new run;
// one it accepted fails with the close (updateStage); one the task
// rejected or completed before gets that failure as its outcome instead.
func (t *taskMessages) abortClosed(id, st string) {
	switch st {
	case stAdmitted, stSent:
		t.put(updChange{ID: id, Stage: updAborted, Abort: abortClosed})
	case stProvisionallyCompleted:
		t.put(updChange{ID: id, Stage: updCompleted, Outcome: pj(abortedUpdateOutcome())})
	case stProvisionallyAccepted, stAccepted:
	default: // completed or aborted already: the server's abort leaves it
		return
	}
	t.handled[id], t.aborted[id] = true, true
}

func (t *taskMessages) unknown(id string) error {
	return badCommandf(badUpdateMessage,
		"update %s wasn't found on the server. This is most likely a transient error which will be resolved automatically by retries", id)
}

// invalidTransition is the server's refusal of a message its update's
// state does not take (Update.checkStateSet).
func (t *taskMessages) invalidTransition(id string, msg proto.Message, st string) error {
	return badCommandf(badUpdateMessage,
		"invalid state transition attempted for Update %s: received %T message while in state %s", id, msg, st)
}

func (t *taskMessages) reject(id string, outcome *updatepb.Outcome) {
	t.handled[id], t.rejected[id] = true, true
	t.out.rejected = append(t.out.rejected, id)
	t.change(id, updRejected, outcome)
}

// change records an update's new stage; a later change of the same task
// replaces an earlier one (accepted, then completed).
func (t *taskMessages) change(id, stage string, outcome *updatepb.Outcome) {
	c := updChange{ID: id, Stage: stage}
	if outcome != nil {
		c.Outcome = pj(outcome)
	}
	t.put(c)
}

func (t *taskMessages) put(c updChange) {
	for i := range t.out.changes {
		if t.out.changes[i].ID == c.ID {
			t.out.changes[i] = c
			return
		}
	}
	t.out.changes = append(t.out.changes, c)
}
