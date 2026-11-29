package temporalcompat

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
)

// updRecord is an update of a run (updPath). The RPC that admits the
// update and the round that accepts, completes or rejects it write it, both
// under the workflow ID's record lock.
type updRecord struct {
	UpdateID string          `json:"update_id"`
	Stage    string          `json:"stage"`
	Outcome  json.RawMessage `json:"outcome,omitempty"` // protojson Outcome: completed or rejected
}

func updPath(ns, runID, updateID string) string {
	h := sha256.Sum256([]byte(updateID))
	return "/temporal/" + nsKey(ns) + "/upd/" + runID + "/" + hex.EncodeToString(h[:])
}

// updChange is what a round writes to an update's record.
type updChange struct {
	ID      string          `json:"id"`
	Stage   string          `json:"stage"` // accepted, completed or rejected
	Outcome json.RawMessage `json:"outcome,omitempty"`
}

// writeUpdates writes a round's update changes in its transaction.
func writeUpdates(tx context.Context, st storage.Storage, ns, runID string, changes []updChange) error {
	for _, c := range changes {
		path := updPath(ns, runID, c.ID)
		obj, err := st.FSGet(tx, path)
		if err != nil {
			return err
		}
		var version int64
		if obj != nil {
			version = obj.Version
		}
		if err := writeRecord(tx, st, path, updRecord{UpdateID: c.ID, Stage: c.Stage, Outcome: c.Outcome}, version); err != nil {
			return err
		}
	}
	return nil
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

func unprocessedUpdateOutcome() *updatepb.Outcome {
	return failureOutcome(&failurepb.Failure{
		Message: "Workflow Update is rejected because it wasn't processed by worker. Probably, Workflow Update is not supported by the worker.",
		Source:  "Server",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type: "UnprocessedUpdate", NonRetryable: true,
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
// accepting, as a Temporal server words it.
const abortedByCloseMessage = "workflow update was aborted by closing workflow"

func errUpdateNotFound(id string) error {
	return serviceerror.NewNotFoundf("update %q not found", id)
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
	// A rejected update leaves nothing behind on a Temporal server: polling
	// it finds no update.
	ur, err := readRecord[updRecord](ctx, st, updPath(f.opts.Namespace, runID, id))
	if err != nil {
		return nil, err
	}
	if ur == nil || ur.Stage == updRejected {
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
// has seen is not admitted again, unless the update was rejected: a
// rejection leaves no trace on a Temporal server, so the ID can be used
// again.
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
		if ur != nil && ur.Stage != updRejected {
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

// admitIn admits an update into a run in tx: it writes the update's record
// (stage admitted; version is the record's, 0 for a new one) and puts the
// request into the run's inbox. Waking the run is the caller's, after the
// commit.
func admitIn(tx context.Context, st storage.Storage, ns, runID string, upd *updatepb.Request, version int64) (*sentMessage, error) {
	id := upd.GetMeta().GetUpdateId()
	if err := writeRecord(tx, st, updPath(ns, runID, id), updRecord{UpdateID: id, Stage: updAdmitted}, version); err != nil {
		return nil, err
	}
	msgID, data, err := publishInbox(tx, st, runID, InboxMessage{Kind: "update", Update: pj(upd)})
	if err != nil {
		return nil, err
	}
	return &sentMessage{runID: runID, id: msgID, data: data}, nil
}

// validateUpdate checks an update request as a Temporal server's frontend
// does, and fills in what it fills in: an update ID, the wait stage
// ACCEPTED.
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
		req.WaitPolicy.LifecycleStage = enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED
	case enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED:
		return serviceerror.NewPermissionDenied("UpdateWorkflowExecution issued asynchronously and waiting on update admitted is not supported.", "")
	}
	return nil
}

// waitUpdate waits until the update reaches stage want, or for the long
// poll, and reports the stage it reached, with the outcome once it is
// completed. An update that its run can no longer complete is NotFound (the
// run closed before accepting it) or completed with a failure (the run
// closed after accepting it).
func (f *Frontend) waitUpdate(ctx context.Context, runID, id string, want enumspb.UpdateWorkflowExecutionLifecycleStage) (enumspb.UpdateWorkflowExecutionLifecycleStage, *updatepb.Outcome, error) {
	wait := updateLongPoll
	if dl, ok := ctx.Deadline(); ok {
		// Answer before the caller gives up, so that it asks again.
		wait = min(wait, time.Until(dl)*9/10)
	}
	stop := time.NewTimer(wait)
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
// read after a closed run is in its final state.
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
	case updAccepted:
		if rr.Status != statusRunning {
			return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED, abortedUpdateOutcome(), nil
		}
		return enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED, nil, nil
	}
	if rr.Status != statusRunning {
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
}

// takeUpdate takes an update request from the inbox: the next task
// delivers it.
func (r *run) takeUpdate(m InboxMessage) {
	req := &updatepb.Request{}
	if err := decodeInto(m.Update, req); err != nil {
		r.log.Warn("inbox: an update request that does not decode", "error", err)
		return
	}
	id := req.GetMeta().GetUpdateId()
	if _, ok := r.updates[id]; ok {
		return
	}
	r.updates[id] = &updState{req: req}
	r.admitted = append(r.admitted, id)
}

// rejectUpdates forgets updates a task rejected.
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
	}
}

// updateMessages are the requests a workflow task delivers: the updates
// taken and neither accepted nor rejected yet, sequenced after the event
// before the task's started event, as on a Temporal server.
func (r *run) updateMessages(startedID int64) ([]*protocolpb.Message, error) {
	msgs := make([]*protocolpb.Message, 0, len(r.admitted))
	for _, id := range r.admitted {
		if r.updates[id].durable {
			// Its UpdateAdmitted event carries it to the worker, as on a
			// Temporal server (Update.Send).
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

// roundUpdates is what a completed task did to updates.
type roundUpdates struct {
	changes  []updChange
	rejected []string
}

// taskMessages handles the protocol messages of a completed workflow task:
// a message a command names when the command comes, the others after the
// commands, as on a Temporal server.
type taskMessages struct {
	r         *run
	byID      map[string]*protocolpb.Message
	order     []string
	handled   map[string]bool  // updates accepted or rejected in the task
	accepted  map[string]int64 // updates accepted in the task: their event
	completed map[string]bool
	out       roundUpdates
}

func (r *run) taskMessages(msgs []*protocolpb.Message) *taskMessages {
	t := &taskMessages{
		r: r, byID: make(map[string]*protocolpb.Message, len(msgs)),
		handled: map[string]bool{}, accepted: map[string]int64{}, completed: map[string]bool{},
	}
	for _, m := range msgs {
		if _, dup := t.byID[m.GetId()]; !dup {
			t.order = append(t.order, m.GetId())
		}
		t.byID[m.GetId()] = m
	}
	return t
}

const badUpdateMessage = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_UPDATE_WORKFLOW_EXECUTION_MESSAGE

// command handles the message a protocol message command names.
func (t *taskMessages) command(msgID string, add func(proto.Message) *historypb.HistoryEvent) error {
	m, ok := t.byID[msgID]
	if !ok {
		return badCommandf(badUpdateMessage, "ProtocolMessageCommand referenced absent message ID %s", msgID)
	}
	delete(t.byID, msgID)
	return t.message(m, add)
}

// rest handles the messages no command named. After a command that closed
// the run only rejections are taken: nothing follows the close event.
func (t *taskMessages) rest(closing bool, add func(proto.Message) *historypb.HistoryEvent) error {
	for _, id := range t.order {
		m, ok := t.byID[id]
		if !ok {
			continue
		}
		delete(t.byID, id)
		if closing && !m.GetBody().MessageIs((*updatepb.Rejection)(nil)) {
			continue
		}
		if err := t.message(m, add); err != nil {
			return err
		}
	}
	if closing {
		return nil
	}
	// The server rejects what the worker left alone.
	for _, id := range t.r.admitted {
		if !t.handled[id] {
			t.reject(id, unprocessedUpdateOutcome())
		}
	}
	return nil
}

func (t *taskMessages) message(m *protocolpb.Message, add func(proto.Message) *historypb.HistoryEvent) error {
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
	body, err := m.GetBody().UnmarshalNew()
	if err != nil {
		return badCommandf(badUpdateMessage, "protocol message %s: %v", m.GetId(), err)
	}
	id := m.GetProtocolInstanceId()
	admitted := slices.Contains(t.r.admitted, id) && !t.handled[id]
	switch b := body.(type) {
	case *updatepb.Acceptance:
		if !admitted {
			return t.unknown(id)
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
		req := t.r.updates[id].req
		if t.r.updates[id].durable {
			req = nil
		}
		e := add(&historypb.WorkflowExecutionUpdateAcceptedEventAttributes{
			ProtocolInstanceId: id, AcceptedRequestMessageId: id + "/request",
			AcceptedRequestSequencingEventId: b.GetAcceptedRequestSequencingEventId(), AcceptedRequest: req,
		})
		t.handled[id], t.accepted[id] = true, e.GetEventId()
		t.change(id, updAccepted, nil)
	case *updatepb.Rejection:
		if !admitted {
			return t.unknown(id)
		}
		t.reject(id, failureOutcome(b.GetFailure()))
	case *updatepb.Response:
		acceptedID := t.accepted[id]
		if u := t.r.updates[id]; acceptedID == 0 && u != nil {
			acceptedID = u.accepted
		}
		if acceptedID == 0 || t.completed[id] {
			return t.unknown(id)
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
		return badCommandf(badUpdateMessage, "protocol message %s has an unsupported body %T", m.GetId(), body)
	}
	return nil
}

func (t *taskMessages) unknown(id string) error {
	return badCommandf(badUpdateMessage,
		"update %s wasn't found on the server. This is most likely a transient error which will be resolved automatically by retries", id)
}

func (t *taskMessages) reject(id string, outcome *updatepb.Outcome) {
	t.handled[id] = true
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
	for i := range t.out.changes {
		if t.out.changes[i].ID == id {
			t.out.changes[i] = c
			return
		}
	}
	t.out.changes = append(t.out.changes, c)
}
