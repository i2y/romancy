package temporalcompat

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// ResetWorkflowExecution, as a Temporal server v1.28.1 does it
// (resetworkflow.Invoke, ndc.workflowResetter): a new run of the workflow
// ID begins with the events of the base run up to the reset point (the
// event before WorkflowTaskFinishEventId), the reset fails the workflow
// task pending there (resetEvents), reapplies the signals and updates that
// came after the point, in the base run and in the runs that continued it
// as new, and schedules a workflow task. The current run, when it is open,
// is terminated first (identity "history-resetter"), so the inputs it
// holds are written and reapplied.
//
// Not as on a Temporal server: a reset point with child workflows pending
// is refused, as a server refuses it when AllowResetWithPendingChildren is
// off (its default is on: the server reconnects the children to the reset
// run); post-reset operations are not supported; a reset point inside an
// event batch is refused only where the batch can be told from the history
// (atBatchEnd).
func (s *service) ResetWorkflowExecution(ctx context.Context, req *workflowservice.ResetWorkflowExecutionRequest) (*workflowservice.ResetWorkflowExecutionResponse, error) {
	switch {
	case req.GetRequestId() == "":
		return nil, serviceerror.NewInvalidArgument("RequestId is not set on request.")
	case len(req.GetRequestId()) > maxIDLength:
		return nil, serviceerror.NewInvalidArgument("RequestId length exceeds limit.")
	}
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	//nolint:staticcheck // a Temporal server still reads the deprecated reapply type
	if _, ok := enumspb.ResetReapplyType_name[int32(req.GetResetReapplyType())]; !ok {
		return nil, serviceerror.NewInternalf("unknown reset reapply type: %v", req.GetResetReapplyType()) //nolint:staticcheck // as above
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	for _, op := range req.GetPostResetOperations() {
		switch v := op.GetVariant().(type) {
		case *workflowpb.PostResetOperation_UpdateWorkflowOptions_:
			return nil, serviceerror.NewUnimplemented("post reset operation UpdateWorkflowOptions is not supported")
		default:
			return nil, serviceerror.NewInvalidArgumentf("unsupported post reset operation: %T", v)
		}
	}
	var res startResult
	frozen := s.f.openRunID(ctx, &commonpb.WorkflowExecution{WorkflowId: req.GetWorkflowExecution().GetWorkflowId()})
	err := s.f.withFrozen(ctx, frozen, func(ctx context.Context) error {
		return s.f.inTx(ctx, func(tx context.Context) (err error) {
			res, err = s.f.resetIn(tx, req)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	s.f.started(res)
	return &workflowservice.ResetWorkflowExecutionResponse{RunId: res.runID}, nil
}

// identityResetter is the identity of a terminate by a reset
// (consts.IdentityResetter).
const identityResetter = "history-resetter"

// resetIn is ResetWorkflowExecution's transaction.
func (f *Frontend) resetIn(tx context.Context, req *workflowservice.ResetWorkflowExecutionRequest) (startResult, error) {
	ns, wfID := f.opts.Namespace, req.GetWorkflowExecution().GetWorkflowId()
	st := f.app.Storage()
	path := wfPath(ns, wfID)
	rec, version, err := lockRecord[wfRecord](tx, st, path)
	if err != nil {
		return startResult{}, err
	}
	if rec == nil {
		return startResult{}, errWorkflowNotFound(wfID, req.GetWorkflowExecution().GetRunId())
	}
	baseRunID := req.GetWorkflowExecution().GetRunId()
	if baseRunID == "" {
		baseRunID = rec.RunID
	}
	base, _, err := f.historyNow(tx, wfID, baseRunID)
	if err != nil {
		return startResult{}, err
	}
	finish := req.GetWorkflowTaskFinishEventId()
	if finish <= 1 || finish >= nextEventID(base) {
		return startResult{}, serviceerror.NewInvalidArgument("Workflow task finish ID must be > 1 && <= workflow last event ID.")
	}
	if rec.RequestID == req.GetRequestId() {
		// As on a Temporal server: the current run was created with the
		// request's ID, so the reset is a repeat.
		f.log.Info("Duplicated reset request", "wf", wfID, "run", rec.RunID)
		return startResult{runID: rec.RunID}, nil
	}
	point := finish - 1
	if !atBatchEnd(base, point) {
		return startResult{}, serviceerror.NewInvalidArgumentf(
			"StateRebuilder unable to Rebuild mutable state to event ID: %v, version: %v, this event must be at the boundary", point, 0)
	}
	if len(pendingChildren(base[:point])) > 0 {
		return startResult{}, serviceerror.NewInvalidArgument("WorkflowResetter encountered pending child workflows.")
	}
	task := taskAt(base[:point])
	if task == nil {
		return startResult{}, serviceerror.NewInvalidArgumentf(
			"Can only reset workflow to event ID in range [WorkflowTaskScheduled +1, WorkflowTaskStarted + 1]: %v", finish)
	}
	resetRunID := uuid.NewString()
	res := startResult{runID: resetRunID, started: true}
	if rec.Open {
		if err := f.terminateIn(tx, rec, req.GetReason(), identityResetter, nil, nil); err != nil {
			return startResult{}, err
		}
		res.terminated = rec.RunID
	}
	// The base run's history now, with what the terminate wrote, and the
	// runs that continued it as new: the events after the point are
	// reapplied.
	v, err := f.view(tx, wfID, baseRunID)
	if err != nil {
		return startResult{}, err
	}
	prefix := v.events[:point]
	later := v.events[point:]
	for next := continuedAs(v.events); next != ""; {
		nv, err := f.view(tx, wfID, next)
		if err != nil {
			return startResult{}, err
		}
		later = append(later, nv.events...)
		next = continuedAs(nv.events)
	}
	now := time.Now().UTC()
	events, updates := resetEvents(prefix, task, later, resetExcludes(req), req.GetReason(), baseRunID, resetRunID,
		now, f.continueAsNewReasons)
	attrs := events[0].GetWorkflowExecutionStartedEventAttributes()
	in := StartInput{
		Namespace: ns, WorkflowID: wfID, RunID: resetRunID, Attrs: pj(attrs), StartTime: now,
		RequestID: req.GetRequestId(), UserMetadata: v.in.UserMetadata,
		Reset: &ResetStart{BaseRunID: baseRunID, History: pj(&historypb.History{Events: events})},
	}
	if err := createRun(tx, st, newRun{in: in, attrs: attrs}); err != nil {
		return startResult{}, err
	}
	if err := upsertRunAttributes(tx, st, ns, resetRunID, prefix); err != nil {
		return startResult{}, err
	}
	for _, id := range updates {
		if err := writeRecord(tx, st, updPath(ns, resetRunID, id), updRecord{UpdateID: id, Stage: updAdmitted}, 0); err != nil {
			return startResult{}, err
		}
	}
	next := &wfRecord{
		Namespace: ns, WorkflowID: wfID, RunID: resetRunID, FirstRunID: attrs.GetFirstExecutionRunId(), Open: true,
		Status: statusRunning, RequestID: req.GetRequestId(), Schedule: rec.Schedule, Signals: countEvents(events, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED),
	}
	if err := writeRecord(tx, st, path, next, version); err != nil {
		return startResult{}, err
	}
	basePath := runPath(ns, baseRunID)
	rr, rrVersion, err := lockRecord[runRecord](tx, st, basePath)
	if err != nil {
		return startResult{}, err
	}
	if rr != nil {
		rr.ResetRunID = resetRunID
		if err := writeRecord(tx, st, basePath, rr, rrVersion); err != nil {
			return startResult{}, err
		}
	}
	f.log.Info("execution reset", "wf", wfID, "base", baseRunID, "point", point, "run", resetRunID, "events", len(events))
	return res, nil
}

// atBatchEnd reports whether event point ends one of the event batches a
// Temporal server writes, as a reset point must (StateRebuilder: "this
// event must be at the boundary"), as far as the history tells. A workflow
// task's started event always ends one (AddWorkflowTaskStartedEvent
// flushes the batch). These do not: the start, written with the first
// task's scheduled event unless the task waits for a backoff; a task's
// scheduled event written with its started event (a later attempt's, which
// its completion writes; a task that a completion returned; a retry that
// inputs reached, which takeTask starts as it schedules it); an activity's
// started event, written with its close; the failure that a reset or a
// close writes with the events after it; an event written with the task it
// scheduled; a completion's events but its last. A completion's batch also
// takes the inputs that waited for it, which the history does not tell
// from later ones: no workflow task is pending there, so such a reset
// point is refused all the same, with another message. A speculative
// task's events, which its completion writes, are not told from a task's.
func atBatchEnd(events []*historypb.HistoryEvent, point int64) bool {
	if point >= int64(len(events)) {
		return true
	}
	e, next := events[point-1], events[point]
	var after *historypb.HistoryEvent
	if point+1 < int64(len(events)) {
		after = events[point+1]
	}
	backoff := events[0].GetWorkflowExecutionStartedEventAttributes().GetFirstWorkflowTaskBackoff().AsDuration() > 0
	switch e.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED:
		return backoff
	case enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED:
		return e.GetWorkflowTaskScheduledEventAttributes().GetAttempt() <= 1 && !startedWith(e, next)
	case enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED:
		return true
	case enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED:
		switch e.GetWorkflowTaskFailedEventAttributes().GetCause() {
		case enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW, enumspb.WORKFLOW_TASK_FAILED_CAUSE_FORCE_CLOSE_COMMAND,
			enumspb.WORKFLOW_TASK_FAILED_CAUSE_FAILOVER_CLOSE_COMMAND:
			return false
		}
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
		return false
	}
	completing := e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED || commandEvent(e.GetEventType())
	switch t := next.GetEventType(); {
	case t == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED:
		switch {
		case next.GetWorkflowTaskScheduledEventAttributes().GetAttempt() > 1:
			return true
		case startedWith(next, after):
			return !completing
		}
		// The first task after the start's backoff has a batch of its own.
		return backoff && !slices.ContainsFunc(events[:point], func(x *historypb.HistoryEvent) bool {
			return x.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED
		})
	case completing && (commandEvent(t) || t == enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED): // an activity no worker had started
		return false
	}
	return true
}

// startedWith reports whether started is the WorkflowTaskStarted event of
// the task that sched schedules, written with it: a task that a completion
// returned (inlineRequestID), or a retry that inputs reached, which
// takeTask starts at the time it schedules it.
func startedWith(sched, started *historypb.HistoryEvent) bool {
	s := started.GetWorkflowTaskStartedEventAttributes()
	return s != nil && s.GetScheduledEventId() == sched.GetEventId() &&
		(started.GetEventTime().AsTime().Equal(sched.GetEventTime().AsTime()) || s.GetRequestId() == inlineRequestID)
}

// commandEvent reports whether events of type t are only written by the
// commands of a completed workflow task, in the completion's batch.
func commandEvent(t enumspb.EventType) bool {
	switch t {
	case enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED,
		enumspb.EVENT_TYPE_TIMER_STARTED, enumspb.EVENT_TYPE_TIMER_CANCELED, enumspb.EVENT_TYPE_MARKER_RECORDED,
		enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED,
		enumspb.EVENT_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED,
		enumspb.EVENT_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION_INITIATED,
		enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES, enumspb.EVENT_TYPE_WORKFLOW_PROPERTIES_MODIFIED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_COMPLETED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED,
		enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return true
	}
	return false
}

// resetTask is the workflow task pending at a reset point, as a Temporal
// server rebuilds the run to it (GetPendingWorkflowTask): its scheduled
// event, and its started event when a worker started it; or, after a task
// failed or timed out, the retry that the history has no events of yet
// (retry).
type resetTask struct {
	sched, started *historypb.HistoryEvent
	retry          bool
}

// taskAt is the workflow task pending after events, nil when none is.
func taskAt(events []*historypb.HistoryEvent) *resetTask {
	var t *resetTask
	for _, e := range events {
		switch e.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED:
			t = &resetTask{sched: e}
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED:
			if t != nil && e.GetWorkflowTaskStartedEventAttributes().GetScheduledEventId() == t.sched.GetEventId() {
				t.started = e
			}
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
			t = nil
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED, enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT:
			// As ApplyTransientWorkflowTaskScheduled, the task is retried,
			// unless the failure starts the attempts again (a reset's, a
			// failover's) or closes the run. A task of a sticky queue is
			// retried at once by a task that the history has.
			t = &resetTask{retry: true}
			switch e.GetWorkflowTaskFailedEventAttributes().GetCause() {
			case enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW, enumspb.WORKFLOW_TASK_FAILED_CAUSE_FAILOVER_CLOSE_COMMAND,
				enumspb.WORKFLOW_TASK_FAILED_CAUSE_FORCE_CLOSE_COMMAND:
				t = nil
			}
		}
	}
	return t
}

// continuedAs is the run that continued the run of events as new, empty
// when none did.
func continuedAs(events []*historypb.HistoryEvent) string {
	if len(events) == 0 {
		return ""
	}
	return events[len(events)-1].GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
}

// resetExcludes is the set of event types a reset does not reapply, as a
// Temporal server computes it (GetResetReapplyExcludeTypes): the deprecated
// reapply type's (its default, ALL_ELIGIBLE, excludes none) and the
// exclude types.
func resetExcludes(req *workflowservice.ResetWorkflowExecutionRequest) map[enumspb.ResetReapplyExcludeType]bool {
	ex := map[enumspb.ResetReapplyExcludeType]bool{}
	switch req.GetResetReapplyType() { //nolint:staticcheck // a Temporal server still reads the deprecated reapply type
	case enumspb.RESET_REAPPLY_TYPE_SIGNAL:
		ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_UPDATE] = true
	case enumspb.RESET_REAPPLY_TYPE_NONE:
		ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_SIGNAL] = true
		ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_UPDATE] = true
	}
	for _, t := range req.GetResetReapplyExcludeTypes() {
		ex[t] = true
	}
	return ex
}

// excludesAll reports whether ex excludes every reapply exclude type, when
// a Temporal server reapplies nothing (shouldExcludeAllReapplyEvents).
func excludesAll(ex map[enumspb.ResetReapplyExcludeType]bool) bool {
	for n := range enumspb.ResetReapplyExcludeType_name {
		if t := enumspb.ResetReapplyExcludeType(n); t != enumspb.RESET_REAPPLY_EXCLUDE_TYPE_UNSPECIFIED && !ex[t] {
			return false
		}
	}
	return true
}

// resetEvents is the history a reset run begins with, as a Temporal
// server's reset writes it: prefix (the base run's events up to the reset
// point), the events that fail the pending task, then the signals and
// updates of later that ex does not exclude, reapplied (reapplyEvents); and
// the IDs of the updates it reapplied. The reset run schedules its first
// task itself.
//
// As failWorkflowTask fails the task: the history service starts it when
// no worker did, with the request ID of a task no worker took
// (AddWorkflowTaskStartedEvent), then it fails with RESET_WORKFLOW. A
// retry the run has pending after a failure is written as a task of its
// own first (rebuilt, its scheduled event ID is never the next event's, so
// AddWorkflowTaskStartedEvent converts it); a retry that a worker started
// gets no events (AddWorkflowTaskFailedEvent writes none for a transient
// task), though the run's attempts start again all the same.
func resetEvents(prefix []*historypb.HistoryEvent, task *resetTask, later []*historypb.HistoryEvent,
	ex map[enumspb.ResetReapplyExcludeType]bool, reason, baseRunID, resetRunID string, now time.Time,
	suggest func(size, count int64) []enumspb.SuggestContinueAsNewReason,
) (events []*historypb.HistoryEvent, updates []string) {
	events = make([]*historypb.HistoryEvent, 0, len(prefix)+2)
	var size int64
	for _, e := range prefix {
		events = append(events, proto.Clone(e).(*historypb.HistoryEvent))
		size += eventBytes(e)
	}
	id := int64(len(prefix)) + 1
	var added []*historypb.HistoryEvent
	add := func(e *historypb.HistoryEvent) {
		e.EventId = id
		id++
		added = append(added, e)
	}
	reasons := suggest(size, id) // before a converted retry's scheduled event
	sched, started := task.sched, task.started
	if task.retry {
		a := prefix[0].GetWorkflowExecutionStartedEventAttributes()
		add(newEvent(now, &historypb.WorkflowTaskScheduledEventAttributes{
			TaskQueue:           &taskqueuepb.TaskQueue{Name: a.GetTaskQueue().GetName(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			StartToCloseTimeout: durationpb.New(a.GetWorkflowTaskTimeout().AsDuration()), Attempt: 1,
		}))
		sched = added[len(added)-1]
	}
	if sched.GetWorkflowTaskScheduledEventAttributes().GetAttempt() <= 1 {
		if started == nil {
			add(newEvent(now, &historypb.WorkflowTaskStartedEventAttributes{
				ScheduledEventId: sched.GetEventId(), Identity: identityHistoryService, RequestId: "emptyUuid",
				HistorySizeBytes: size, SuggestContinueAsNew: len(reasons) > 0, SuggestContinueAsNewReasons: reasons,
			}))
			started = added[len(added)-1]
		}
		add(newEvent(now, &historypb.WorkflowTaskFailedEventAttributes{
			ScheduledEventId: sched.GetEventId(), StartedEventId: started.GetEventId(),
			Cause:    enumspb.WORKFLOW_TASK_FAILED_CAUSE_RESET_WORKFLOW,
			Failure:  &failurepb.Failure{Message: reason, FailureInfo: &failurepb.Failure_ResetWorkflowFailureInfo{ResetWorkflowFailureInfo: &failurepb.ResetWorkflowFailureInfo{}}},
			Identity: identityHistoryService, BaseRunId: baseRunID, NewRunId: resetRunID,
		}))
	}
	if !excludesAll(ex) {
		for _, e := range reapplyEvents(later, ex, now) {
			if a := e.GetWorkflowExecutionUpdateAdmittedEventAttributes(); a != nil {
				updates = append(updates, a.GetRequest().GetMeta().GetUpdateId())
			}
			add(e)
		}
	}
	return append(events, withTaskIDs(added)...), updates
}

// reapplyEvents are the events a reset reapplies from later, written at
// now, as a Temporal server reapplies them (reapplyEvents with isReset):
// signals, unless ex excludes them; updates admitted, or accepted with
// their request (an accepted one without it follows its admission), as
// updates admitted again, unless ex excludes them. Cancel requests and
// terminates are not reapplied by a reset, nor are the events of a pending
// child (there is none: resetIn refuses them).
func reapplyEvents(later []*historypb.HistoryEvent, ex map[enumspb.ResetReapplyExcludeType]bool, now time.Time) []*historypb.HistoryEvent {
	var out []*historypb.HistoryEvent
	for _, e := range later {
		switch e.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED:
			if ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_SIGNAL] {
				continue
			}
			a := e.GetWorkflowExecutionSignaledEventAttributes()
			r := newEvent(now, &historypb.WorkflowExecutionSignaledEventAttributes{
				SignalName: a.GetSignalName(), Input: a.GetInput(), Identity: a.GetIdentity(), Header: a.GetHeader(),
			})
			r.Links = e.GetLinks()
			out = append(out, r)
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ADMITTED:
			if ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_UPDATE] {
				continue
			}
			a := e.GetWorkflowExecutionUpdateAdmittedEventAttributes()
			out = append(out, newEvent(now, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
				Request: a.GetRequest(), Origin: a.GetOrigin(),
			}))
		case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED:
			a := e.GetWorkflowExecutionUpdateAcceptedEventAttributes()
			if ex[enumspb.RESET_REAPPLY_EXCLUDE_TYPE_UPDATE] || a.GetAcceptedRequest() == nil {
				continue
			}
			out = append(out, newEvent(now, &historypb.WorkflowExecutionUpdateAdmittedEventAttributes{
				Request: a.GetAcceptedRequest(), Origin: enumspb.UPDATE_ADMITTED_EVENT_ORIGIN_REAPPLY,
			}))
		}
	}
	return out
}

// countEvents is the number of events of type t.
func countEvents(events []*historypb.HistoryEvent, t enumspb.EventType) int64 {
	var n int64
	for _, e := range events {
		if e.GetEventType() == t {
			n++
		}
	}
	return n
}
