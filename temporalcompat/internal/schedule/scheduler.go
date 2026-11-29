package schedule

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	workflowservice "go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultCatchupWindow = 365 * 24 * time.Hour
	minimumCatchupWindow = 10 * time.Second
	maxBufferedStarts    = 1000
	recentActionLimit    = 10
	futureActionLimit    = 10
	// backfillsPerIteration is how many backfill starts one turn adds.
	backfillsPerIteration = 10
	// retentionTime is how long a schedule with nothing more to do lives
	// after its last event.
	retentionTime = 7 * 24 * time.Hour
)

// Scheduler is the state of one schedule: what a Temporal server's
// scheduler workflow (service/worker/scheduler, v1.28) keeps and decides.
// The methods are pure: the caller passes the time, carries out the
// actions and reports back.
type Scheduler struct {
	Namespace   string
	NamespaceID string                   // with ID, the seed of the jitter
	ID          string                   // the schedule ID
	Schedule    *schedulepb.Schedule     // spec in canonical form (Canonical), action, policies, state
	Info        *schedulepb.ScheduleInfo // FutureActionTimes and BufferSize are left empty here (Describe fills them)
	// LastProcessed is where Advance continues: the actual time of the last
	// start it buffered, or the time it last skipped to while no action
	// could be taken (as the server's LastProcessedTime with UseLastAction).
	// Action times it dropped (missed or before an update) come after it,
	// and are dropped again on each turn until a start is buffered.
	LastProcessed time.Time
	Buffer        []BufferedStart
	// Backfills are the backfill requests not yet fully buffered.
	Backfills []Backfill
	// ConflictToken counts the changes Describe's conflict token reflects.
	ConflictToken        int64
	LastCompletionResult *commonpb.Payloads
	ContinuedFailure     *failurepb.Failure

	spec *Spec
}

// BufferedStart is a start waiting in the buffer.
type BufferedStart struct {
	Nominal, Actual time.Time
	OverlapPolicy   enumspb.ScheduleOverlapPolicy // UNSPECIFIED: the schedule's policy when the start is processed
	Manual          bool                          // a trigger or a backfill
}

// Backfill is an ongoing backfill: the action times whose actual time is
// after After and not after End.
type Backfill struct {
	After, End    time.Time
	OverlapPolicy enumspb.ScheduleOverlapPolicy
}

// ActionKind is what an Action asks the caller to do.
type ActionKind int

const (
	ActionStart ActionKind = iota + 1
	ActionCancel
	ActionTerminate
)

// Action is a start, cancel or terminate the caller carries out.
type Action struct {
	Kind ActionKind
	// ActionStart:
	Start    *workflowservice.StartWorkflowExecutionRequest
	Buffered BufferedStart
	// Overlapping is set for an ALLOW_ALL start: the schedule does not
	// track it in RunningWorkflows, so Closed never hears of it.
	Overlapping bool
	// ActionCancel, ActionTerminate:
	Execution *commonpb.WorkflowExecution
}

// ErrConflict is Update's answer to a conflict token that is not the
// current one.
var ErrConflict = errors.New("schedule: conflict token does not match")

func validateSchedule(sched *schedulepb.Schedule) (*Spec, error) {
	if sched == nil {
		return nil, errors.New("invalid schedule: missing schedule")
	}
	if sched.Spec == nil {
		return nil, errors.New("invalid schedule: missing spec")
	}
	compiled, err := Compile(sched.Spec)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule: %v", err)
	}
	action := sched.GetAction().GetStartWorkflow()
	if action == nil {
		return nil, errors.New("invalid schedule: missing start workflow action")
	}
	if action.WorkflowId == "" {
		return nil, errors.New("invalid schedule: start workflow action has an empty workflow id")
	}
	if action.GetWorkflowType().GetName() == "" {
		return nil, errors.New("invalid schedule: start workflow action has an empty workflow type name")
	}
	if action.GetTaskQueue().GetName() == "" {
		return nil, errors.New("invalid schedule: start workflow action has an empty task queue name")
	}
	if catchup := sched.GetPolicies().GetCatchupWindow(); catchup != nil && catchup.AsDuration() < 0 {
		return nil, errors.New("invalid schedule: catchup window is negative")
	}
	return compiled, nil
}

func cloneMessage[T proto.Message](message T) T {
	value := reflect.ValueOf(message)
	if !value.IsValid() || (value.Kind() == reflect.Pointer && value.IsNil()) {
		var zero T
		return zero
	}
	return proto.Clone(message).(T)
}

// normalizeScheduleCopy is a copy of sched with the canonical spec and, as
// the server's ensureFields does, the default overlap policy (SKIP) and
// catchup window written in, so that Describe shows them.
func normalizeScheduleCopy(sched *schedulepb.Schedule, compiled *Spec) *schedulepb.Schedule {
	out := cloneMessage(sched)
	out.Spec = compiled.Canonical()
	if out.Policies == nil {
		out.Policies = &schedulepb.SchedulePolicies{}
	}
	if out.Policies.OverlapPolicy == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		out.Policies.OverlapPolicy = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}
	out.Policies.CatchupWindow = durationpb.New(catchupWindow(out.Policies))
	if out.State == nil {
		out.State = &schedulepb.ScheduleState{}
	}
	return out
}

// New validates sched and creates the state of a new schedule at now, then
// applies initialPatch (which may be nil). namespaceID and id seed the
// jitter, as the namespace's ID and the schedule ID do on a server.
// Validate checks a schedule as New and Update do.
func Validate(sched *schedulepb.Schedule) error {
	_, err := validateSchedule(sched)
	return err
}

func New(namespace, namespaceID, id string, sched *schedulepb.Schedule, initialPatch *schedulepb.SchedulePatch, now time.Time) (*Scheduler, error) {
	compiled, err := validateSchedule(sched)
	if err != nil {
		return nil, err
	}

	s := &Scheduler{
		Namespace:     namespace,
		NamespaceID:   namespaceID,
		ID:            id,
		Schedule:      normalizeScheduleCopy(sched, compiled),
		Info:          &schedulepb.ScheduleInfo{CreateTime: timestamppb.New(now)},
		LastProcessed: now,
		ConflictToken: InitialConflictToken,
		spec:          compiled,
	}
	if initialPatch != nil {
		s.Patch(initialPatch, now)
	}
	return s, nil
}

func (s *Scheduler) jitterSeed() string {
	return s.NamespaceID + "-" + s.ID
}

// catchupWindow is the server's getCatchupWindow: 365 days when unset, and
// at least 10 seconds.
func catchupWindow(policies *schedulepb.SchedulePolicies) time.Duration {
	window := defaultCatchupWindow
	if configured := policies.GetCatchupWindow(); configured != nil {
		window = configured.AsDuration()
		if window < minimumCatchupWindow {
			window = minimumCatchupWindow
		}
	}
	return window
}

func (s *Scheduler) addStart(nominal, actual time.Time, overlap enumspb.ScheduleOverlapPolicy, manual bool) {
	if len(s.Buffer) >= maxBufferedStarts {
		s.Info.BufferDropped++
		return
	}
	s.Buffer = append(s.Buffer, BufferedStart{
		Nominal:       nominal,
		Actual:        actual,
		OverlapPolicy: overlap,
		Manual:        manual,
	})
}

// canTake is the server's canTakeScheduledAction. A manual start (a
// trigger or a backfill) always goes ahead and uses no remaining action.
// Otherwise a paused schedule takes nothing, and a limited one takes an
// action while it has some left; decrement uses it up.
func (s *Scheduler) canTake(manual, decrement bool) bool {
	if manual {
		return true
	}
	state := s.Schedule.GetState()
	if state.GetPaused() {
		return false
	}
	if !state.GetLimitedActions() {
		return true
	}
	if state.GetRemainingActions() > 0 {
		if decrement {
			state.RemainingActions--
			s.ConflictToken++
		}
		return true
	}
	return false
}

// processTimeRange is the server's processTimeRange: it buffers the action
// times whose actual time is in (start, end], at most *limit of them when
// limit is set. next is the actual time of the last one buffered when the
// limit ran out, else the first one after end (zero when there is none);
// last is the actual time of the last one buffered, or start.
//
// A scheduled range (not manual) is skipped whole while no action can be
// taken (paused, or no actions left), and then last is end. In it, a time
// before the last Update is dropped, and one older than the catchup window
// at end is counted as missed.
func (s *Scheduler) processTimeRange(start, end time.Time, overlap enumspb.ScheduleOverlapPolicy, manual bool, limit *int) (next, last time.Time) {
	seed := s.jitterSeed()
	if !s.canTake(manual, false) {
		_, next, _ = s.spec.Next(end, seed)
		return next, end
	}
	window := catchupWindow(s.Schedule.GetPolicies())
	last = start
	for t := start; ; {
		nominal, actual, ok := s.spec.Next(t, seed)
		if !ok || actual.After(end) {
			return actual, last
		}
		t = actual
		if updated := s.Info.GetUpdateTime(); !manual && updated != nil && updated.AsTime().After(actual) {
			continue
		}
		if !manual && end.Sub(actual) > window {
			s.Info.MissedCatchupWindow++
			continue
		}
		s.addStart(nominal, actual, overlap, manual)
		last = actual
		if limit != nil {
			*limit--
			if *limit <= 0 {
				return actual, last
			}
		}
	}
}

// Advance buffers the action times from LastProcessed to now, as one turn
// of the server's scheduler loop does before it handles signals. A now
// before LastProcessed (the clock went back) processes nothing. next is the
// first action time after now (zero when there is none), which NextWakeup
// and RetentionExpiration take.
func (s *Scheduler) Advance(now time.Time) (next time.Time) {
	if now.Before(s.LastProcessed) {
		now = s.LastProcessed
	}
	next, s.LastProcessed = s.processTimeRange(s.LastProcessed, now, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED, false, nil)
	return next
}

// ProcessBackfills buffers the next starts of the ongoing backfills, as one
// turn of the server's loop does: at most 10, and none while the buffer is
// half full.
func (s *Scheduler) ProcessBackfills() {
	limit := backfillsPerIteration
	for len(s.Backfills) > 0 && limit > 0 && len(s.Buffer) < maxBufferedStarts/2 {
		b := &s.Backfills[0]
		next, _ := s.processTimeRange(b.After, b.End, b.OverlapPolicy, true, &limit)
		if next.IsZero() || next.After(b.End) {
			s.Backfills = s.Backfills[1:]
		} else {
			b.After = next
		}
	}
	if len(s.Backfills) == 0 {
		s.Backfills = nil
	}
}

// Patch applies a patch at now, in the server's order: the trigger, the
// backfills, then pause and unpause. A backfill is queued (ProcessBackfills
// buffers it); one beyond 1000 queued backfills is dropped and counted in
// BufferDropped.
func (s *Scheduler) Patch(p *schedulepb.SchedulePatch, now time.Time) {
	if p == nil {
		return
	}
	if trigger := p.GetTriggerImmediately(); trigger != nil {
		s.addStart(now, now, trigger.GetOverlapPolicy(), true)
	}
	for _, b := range p.GetBackfillRequest() {
		if b.GetStartTime() == nil || b.GetEndTime() == nil {
			continue
		}
		if len(s.Backfills) >= maxBufferedStarts {
			s.Info.BufferDropped++
			continue
		}
		// The start is inclusive: begin just before it.
		s.Backfills = append(s.Backfills, Backfill{
			After: b.GetStartTime().AsTime().Add(-time.Millisecond), End: b.GetEndTime().AsTime(),
			OverlapPolicy: b.GetOverlapPolicy(),
		})
	}
	if p.GetPause() != "" {
		s.Schedule.State.Paused = true
		s.Schedule.State.Notes = p.GetPause()
		s.ConflictToken++
	}
	if p.GetUnpause() != "" {
		s.Schedule.State.Paused = false
		s.Schedule.State.Notes = p.GetUnpause()
		s.ConflictToken++
	}
}

// InitialConflictToken is the token of a new schedule, which
// CreateSchedule answers with (an initial patch that pauses has already
// changed it, as on a server).
const InitialConflictToken = 1

// EncodeConflictToken is the token a response carries for value: 8 bytes,
// big-endian.
func EncodeConflictToken(value int64) []byte {
	token := make([]byte, 8)
	binary.BigEndian.PutUint64(token, uint64(value))
	return token
}

// DecodeConflictToken is the token value an UpdateSchedule request
// carries: its first 8 bytes, big-endian. A shorter token is 0, which
// skips the check (as on a server).
func DecodeConflictToken(token []byte) int64 {
	if len(token) < 8 {
		return 0
	}
	return int64(binary.BigEndian.Uint64(token))
}

// ConflictTokenBytes is the conflict token a response carries.
func (s *Scheduler) ConflictTokenBytes() []byte {
	return EncodeConflictToken(s.ConflictToken)
}

// Update replaces the schedule's spec, action, policies and state at now.
// An invalid schedule is refused first, then a token that is neither 0 nor
// the current one (ErrConflict); either changes nothing. Action times
// before now are not taken afterwards.
func (s *Scheduler) Update(sched *schedulepb.Schedule, token int64, now time.Time) error {
	compiled, err := validateSchedule(sched)
	if err != nil {
		return err
	}
	if token != 0 && token != s.ConflictToken {
		return ErrConflict
	}
	replacement := normalizeScheduleCopy(sched, compiled)
	s.Schedule.Spec = replacement.Spec
	s.Schedule.Action = replacement.Action
	s.Schedule.Policies = replacement.Policies
	s.Schedule.State = replacement.State
	s.spec = compiled
	s.Info.UpdateTime = timestamppb.New(now)
	s.ConflictToken++
	return nil
}

func (s *Scheduler) resolveOverlapPolicy(policy enumspb.ScheduleOverlapPolicy) enumspb.ScheduleOverlapPolicy {
	if policy == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		policy = s.Schedule.GetPolicies().GetOverlapPolicy()
	}
	if policy == enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED {
		policy = enumspb.SCHEDULE_OVERLAP_POLICY_SKIP
	}
	return policy
}

func scheduledPayload(payloadType, value string) *commonpb.Payload {
	data, _ := json.Marshal(value)
	return &commonpb.Payload{
		Metadata: map[string][]byte{
			"encoding": []byte("json/plain"),
			"type":     []byte(payloadType),
		},
		Data: data,
	}
}

func (s *Scheduler) startRequest(buffered BufferedStart) *workflowservice.StartWorkflowExecutionRequest {
	w := s.Schedule.GetAction().GetStartWorkflow()
	copied := cloneMessage(w)

	workflowID := w.WorkflowId
	if !s.Schedule.GetPolicies().GetKeepOriginalWorkflowId() {
		workflowID += "-" + buffered.Nominal.UTC().Truncate(time.Second).Format(time.RFC3339)
	}

	searchAttributes := copied.SearchAttributes
	if searchAttributes == nil {
		searchAttributes = &commonpb.SearchAttributes{}
	}
	if searchAttributes.IndexedFields == nil {
		searchAttributes.IndexedFields = make(map[string]*commonpb.Payload)
	}
	searchAttributes.IndexedFields["TemporalScheduledStartTime"] = scheduledPayload(
		"Datetime",
		buffered.Nominal.UTC().Truncate(time.Second).Format(time.RFC3339Nano),
	)
	searchAttributes.IndexedFields["TemporalScheduledById"] = scheduledPayload("Keyword", s.ID)

	// An ALLOW_ALL start is not tracked: it gets no completion state.
	completion, failure := cloneMessage(s.LastCompletionResult), cloneMessage(s.ContinuedFailure)
	if buffered.OverlapPolicy == enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL {
		completion, failure = nil, nil
	}
	return &workflowservice.StartWorkflowExecutionRequest{
		Namespace:                s.Namespace,
		WorkflowId:               workflowID,
		WorkflowType:             copied.WorkflowType,
		TaskQueue:                copied.TaskQueue,
		Input:                    copied.Input,
		WorkflowExecutionTimeout: copied.WorkflowExecutionTimeout,
		WorkflowRunTimeout:       copied.WorkflowRunTimeout,
		WorkflowTaskTimeout:      copied.WorkflowTaskTimeout,
		Identity:                 s.Identity(),
		WorkflowIdReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		RetryPolicy:              copied.RetryPolicy,
		Memo:                     copied.Memo,
		SearchAttributes:         searchAttributes,
		Header:                   copied.Header,
		LastCompletionResult:     completion,
		ContinuedFailure:         failure,
		UserMetadata:             copied.UserMetadata,
		Priority:                 copied.Priority,
	}
}

// Actions is one pass of the server's processBuffer (and ProcessBuffer)
// over the buffer. It returns the starts to carry out now, or else the
// tracked workflows to cancel or terminate so that a CANCEL_OTHER or
// TERMINATE_OTHER start can follow them.
//
// An ALLOW_ALL start always starts. Of the others, the first starts when
// no tracked workflow runs (a later CANCEL_OTHER or TERMINATE_OTHER one
// replaces it), and each later one follows its overlap policy. A start that
// cannot be taken (paused, no actions left) is dropped and sets again.
//
// The caller reports each start it carried out with Started. It calls
// Actions again while again is set or a start failed (a failed start is
// gone, as on a server).
func (s *Scheduler) Actions() (actions []Action, again bool) {
	if s.Schedule.GetAction().GetStartWorkflow() == nil || len(s.Buffer) == 0 {
		s.Buffer = nil
		return nil, false
	}
	running := len(s.Info.RunningWorkflows) > 0
	var newBuffer, overlapping []BufferedStart
	var nonOverlapping *BufferedStart
	needCancel, needTerminate := false, false
	for _, start := range s.Buffer {
		policy := s.resolveOverlapPolicy(start.OverlapPolicy)
		if policy == enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL {
			overlapping = append(overlapping, start)
			continue
		}
		if !running && nonOverlapping == nil {
			nonOverlapping = &start
			continue
		}
		switch policy {
		case enumspb.SCHEDULE_OVERLAP_POLICY_SKIP:
			s.Info.OverlapSkipped++
		case enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE:
			if len(newBuffer) == 0 {
				newBuffer = append(newBuffer, start)
			} else {
				s.Info.OverlapSkipped++
			}
		case enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL:
			newBuffer = append(newBuffer, start)
		case enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER:
			if running {
				needCancel = true
				newBuffer = append(newBuffer, start)
			} else {
				nonOverlapping = &start
			}
		case enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER:
			if running {
				needTerminate = true
				newBuffer = append(newBuffer, start)
			} else {
				nonOverlapping = &start
			}
		}
	}
	if needCancel || needTerminate {
		overlapping = nil
	}
	s.Buffer = newBuffer

	starts := overlapping
	if nonOverlapping != nil {
		starts = append(starts, *nonOverlapping)
	}
	for i, start := range starts {
		if !s.canTake(start.Manual, true) {
			again = true
			continue
		}
		actions = append(actions, Action{
			Kind: ActionStart, Start: s.startRequest(start), Buffered: start, Overlapping: i < len(overlapping),
		})
	}
	kind := ActionKind(0)
	switch {
	case needTerminate:
		kind = ActionTerminate
	case needCancel:
		kind = ActionCancel
	}
	if kind != 0 {
		for _, execution := range s.Info.RunningWorkflows {
			actions = append(actions, Action{Kind: kind, Execution: cloneMessage(execution)})
		}
	}
	return actions, again
}

// Started records a start the caller carried out at at.
func (s *Scheduler) Started(a Action, runID string, at time.Time) {
	if a.Kind != ActionStart || a.Start == nil {
		return
	}
	s.Info.ActionCount++
	execution := &commonpb.WorkflowExecution{
		WorkflowId: a.Start.WorkflowId,
		RunId:      runID,
	}
	s.Info.RecentActions = append(s.Info.RecentActions, &schedulepb.ScheduleActionResult{
		ScheduleTime:        timestamppb.New(a.Buffered.Actual),
		ActualTime:          timestamppb.New(at),
		StartWorkflowResult: cloneMessage(execution),
		StartWorkflowStatus: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
	})
	if len(s.Info.RecentActions) > recentActionLimit {
		s.Info.RecentActions = s.Info.RecentActions[len(s.Info.RecentActions)-recentActionLimit:]
	}
	if !a.Overlapping {
		s.Info.RunningWorkflows = append(s.Info.RunningWorkflows, execution)
	}
}

// Closed records that a tracked workflow (its workflow ID and first run ID)
// closed with status: its result or failure is the next start's completion
// state, and with PauseOnFailure a failure or timeout pauses the schedule
// (one already paused keeps its notes).
func (s *Scheduler) Closed(exec *commonpb.WorkflowExecution, status enumspb.WorkflowExecutionStatus, result *commonpb.Payloads, failure *failurepb.Failure) {
	if exec == nil {
		return
	}
	index := -1
	for i, running := range s.Info.RunningWorkflows {
		if running.GetWorkflowId() == exec.GetWorkflowId() && running.GetRunId() == exec.GetRunId() {
			index = i
			break
		}
	}
	if index < 0 {
		return
	}
	s.Info.RunningWorkflows = append(s.Info.RunningWorkflows[:index], s.Info.RunningWorkflows[index+1:]...)

	for _, recent := range s.Info.RecentActions {
		started := recent.GetStartWorkflowResult()
		if started.GetWorkflowId() == exec.GetWorkflowId() && started.GetRunId() == exec.GetRunId() {
			recent.StartWorkflowStatus = status
		}
	}

	if result != nil {
		s.LastCompletionResult = cloneMessage(result)
		s.ContinuedFailure = nil
	} else if failure != nil {
		s.ContinuedFailure = cloneMessage(failure)
	}

	if (status == enumspb.WORKFLOW_EXECUTION_STATUS_FAILED || status == enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT) &&
		s.Schedule.GetPolicies().GetPauseOnFailure() && !s.Schedule.State.Paused {
		s.Schedule.State.Paused = true
		if status == enumspb.WORKFLOW_EXECUTION_STATUS_FAILED {
			s.Schedule.State.Notes = fmt.Sprintf("paused due to workflow failure: %s: %s", exec.GetWorkflowId(), failure.GetMessage())
		} else {
			s.Schedule.State.Notes = "paused due to workflow timeout: " + exec.GetWorkflowId()
		}
		s.ConflictToken++
	}
}

// NextWakeup is when the caller runs the next turn (Advance,
// ProcessBackfills, Actions) after one whose Advance returned next, unless
// something wakes it before, as the server's sleep: in a second while an
// ALLOW_ALL backfill goes on, never while no action can be taken (paused,
// no actions left), else at next. A schedule that retention will end wakes
// at RetentionExpiration instead. The zero time is never.
func (s *Scheduler) NextWakeup(now, next time.Time) time.Time {
	if s.hasMoreAllowAllBackfills() {
		next = now.Add(time.Second)
	} else if !s.canTake(false, false) {
		next = time.Time{}
	}
	if expiration := s.RetentionExpiration(next); !expiration.IsZero() {
		next = expiration
	}
	return next
}

// RetentionExpiration is when the schedule ends because it has nothing
// more to do (the server's retention): 7 days after its last event, its
// creation, its last update or its last action. It is the zero time while
// the schedule is paused, while an action can still be taken at next (the
// first action time after the turn), and while an ALLOW_ALL backfill goes
// on.
func (s *Scheduler) RetentionExpiration(next time.Time) time.Time {
	if s.Schedule.GetState().GetPaused() || (!next.IsZero() && s.canTake(false, false)) || s.hasMoreAllowAllBackfills() {
		return time.Time{}
	}
	return s.lastEvent().Add(retentionTime)
}

func (s *Scheduler) hasMoreAllowAllBackfills() bool {
	return len(s.Backfills) > 0 && s.resolveOverlapPolicy(s.Backfills[0].OverlapPolicy) == enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL
}

func (s *Scheduler) lastEvent() time.Time {
	var last time.Time
	if n := len(s.Info.RecentActions); n > 0 {
		last = s.Info.RecentActions[n-1].GetActualTime().AsTime()
	}
	for _, t := range []*timestamppb.Timestamp{s.Info.GetCreateTime(), s.Info.GetUpdateTime()} {
		if t != nil && t.AsTime().After(last) {
			last = t.AsTime()
		}
	}
	return last
}

// futureActionTimes are the next action times after LastProcessed (as on a
// server, which does not start from the current time), at most 10 and at
// most the remaining actions.
func (s *Scheduler) futureActionTimes() []*timestamppb.Timestamp {
	limit := futureActionLimit
	if s.Schedule.GetState().GetLimitedActions() {
		remaining := s.Schedule.GetState().GetRemainingActions()
		if remaining < 0 {
			remaining = 0
		}
		if remaining < int64(limit) {
			limit = int(remaining)
		}
	}

	future := make([]*timestamppb.Timestamp, 0, limit)
	seed := s.jitterSeed()
	t := s.LastProcessed
	for len(future) < limit {
		_, actual, ok := s.spec.Next(t, seed)
		if !ok {
			break
		}
		t = actual
		if updateTime := s.Info.GetUpdateTime(); updateTime != nil && actual.Before(updateTime.AsTime()) {
			continue
		}
		future = append(future, timestamppb.New(actual))
	}
	return future
}

// maxMatchingTimes is the most action times MatchingTimes returns.
const maxMatchingTimes = 1000

// MatchingTimes are the actual action times after start and not after end,
// at most 1000: the server's listMatchingTimes query.
func (s *Scheduler) MatchingTimes(start, end time.Time) []time.Time {
	var out []time.Time
	seed := s.jitterSeed()
	for t := start; len(out) < maxMatchingTimes; {
		_, actual, ok := s.spec.Next(t, seed)
		if !ok || actual.After(end) {
			break
		}
		out = append(out, actual)
		t = actual
	}
	return out
}

// Identity is the identity the schedule's starts, cancels and terminates
// carry.
func (s *Scheduler) Identity() string {
	return "temporal-scheduler-" + s.Namespace + "-" + s.ID
}

// Describe returns copies of the schedule and its info (with BufferSize and
// FutureActionTimes), and the conflict token.
func (s *Scheduler) Describe() (sched *schedulepb.Schedule, info *schedulepb.ScheduleInfo, conflictToken []byte) {
	sched = cloneMessage(s.Schedule)
	CleanSpec(sched.GetSpec())
	info = cloneMessage(s.Info)
	info.BufferSize = int64(len(s.Buffer))
	info.FutureActionTimes = s.futureActionTimes()
	return sched, info, s.ConflictTokenBytes()
}

// ListInfo is the schedule's entry in ListSchedules.
func (s *Scheduler) ListInfo() *schedulepb.ScheduleListInfo {
	spec := s.spec.Canonical()
	spec.TimezoneData = nil
	CleanSpec(spec)

	infoCopy := cloneMessage(s.Info)
	recentCount := len(infoCopy.RecentActions)
	if recentCount > 5 {
		infoCopy.RecentActions = infoCopy.RecentActions[recentCount-5:]
	}

	future := s.futureActionTimes()
	if len(future) > 5 {
		future = future[:5]
	}

	return &schedulepb.ScheduleListInfo{
		Spec:              spec,
		WorkflowType:      cloneMessage(s.Schedule.GetAction().GetStartWorkflow().GetWorkflowType()),
		Notes:             s.Schedule.GetState().GetNotes(),
		Paused:            s.Schedule.GetState().GetPaused(),
		RecentActions:     infoCopy.RecentActions,
		FutureActionTimes: future,
	}
}

type schedulerJSON struct {
	Namespace            string              `json:"namespace"`
	NamespaceID          string              `json:"namespace_id"`
	ID                   string              `json:"id"`
	Schedule             json.RawMessage     `json:"schedule"`
	Info                 json.RawMessage     `json:"info"`
	LastProcessed        string              `json:"last_processed"`
	Buffer               []bufferedStartJSON `json:"buffer"`
	Backfills            []backfillJSON      `json:"backfills,omitempty"`
	ConflictToken        int64               `json:"conflict_token"`
	LastCompletionResult json.RawMessage     `json:"last_completion_result"`
	ContinuedFailure     json.RawMessage     `json:"continued_failure"`
}

type bufferedStartJSON struct {
	Nominal       string                        `json:"nominal"`
	Actual        string                        `json:"actual"`
	OverlapPolicy enumspb.ScheduleOverlapPolicy `json:"overlap_policy"`
	Manual        bool                          `json:"manual"`
}

type backfillJSON struct {
	After         string                        `json:"after"`
	End           string                        `json:"end"`
	OverlapPolicy enumspb.ScheduleOverlapPolicy `json:"overlap_policy"`
}

func formatJSONTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseJSONTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

func marshalProtoJSON(message proto.Message) (json.RawMessage, error) {
	value := reflect.ValueOf(message)
	if !value.IsValid() || (value.Kind() == reflect.Pointer && value.IsNil()) {
		return nil, nil
	}
	encoded, err := protojson.Marshal(message)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func isNullProtoJSON(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

func unmarshalProtoJSON(raw json.RawMessage, message proto.Message) error {
	if isNullProtoJSON(raw) {
		return errors.New("missing proto JSON value")
	}
	return protojson.Unmarshal(raw, message)
}

func unmarshalOptionalProtoJSON(raw json.RawMessage, message proto.Message) error {
	if isNullProtoJSON(raw) {
		return nil
	}
	return protojson.Unmarshal(raw, message)
}

// MarshalJSON encodes the state for storage.
func (s *Scheduler) MarshalJSON() ([]byte, error) {
	scheduleJSON, err := marshalProtoJSON(s.Schedule)
	if err != nil {
		return nil, fmt.Errorf("schedule: marshal schedule: %w", err)
	}
	infoJSON, err := marshalProtoJSON(s.Info)
	if err != nil {
		return nil, fmt.Errorf("schedule: marshal info: %w", err)
	}
	completionJSON, err := marshalProtoJSON(s.LastCompletionResult)
	if err != nil {
		return nil, fmt.Errorf("schedule: marshal last completion result: %w", err)
	}
	failureJSON, err := marshalProtoJSON(s.ContinuedFailure)
	if err != nil {
		return nil, fmt.Errorf("schedule: marshal continued failure: %w", err)
	}

	var buffer []bufferedStartJSON
	if s.Buffer != nil {
		buffer = make([]bufferedStartJSON, len(s.Buffer))
	}
	for i, start := range s.Buffer {
		buffer[i] = bufferedStartJSON{
			Nominal:       formatJSONTime(start.Nominal),
			Actual:        formatJSONTime(start.Actual),
			OverlapPolicy: start.OverlapPolicy,
			Manual:        start.Manual,
		}
	}

	var backfills []backfillJSON
	for _, b := range s.Backfills {
		backfills = append(backfills, backfillJSON{After: formatJSONTime(b.After), End: formatJSONTime(b.End), OverlapPolicy: b.OverlapPolicy})
	}

	return json.Marshal(schedulerJSON{
		Namespace:            s.Namespace,
		NamespaceID:          s.NamespaceID,
		ID:                   s.ID,
		Schedule:             scheduleJSON,
		Info:                 infoJSON,
		LastProcessed:        formatJSONTime(s.LastProcessed),
		Buffer:               buffer,
		Backfills:            backfills,
		ConflictToken:        s.ConflictToken,
		LastCompletionResult: completionJSON,
		ContinuedFailure:     failureJSON,
	})
}

// UnmarshalJSON decodes a stored state and compiles its spec again.
func (s *Scheduler) UnmarshalJSON(data []byte) error {
	var wire schedulerJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}

	decodedSchedule := &schedulepb.Schedule{}
	if err := unmarshalProtoJSON(wire.Schedule, decodedSchedule); err != nil {
		return fmt.Errorf("schedule: unmarshal schedule: %w", err)
	}
	decodedInfo := &schedulepb.ScheduleInfo{}
	if err := unmarshalProtoJSON(wire.Info, decodedInfo); err != nil {
		return fmt.Errorf("schedule: unmarshal info: %w", err)
	}
	decodedCompletion := &commonpb.Payloads{}
	if err := unmarshalOptionalProtoJSON(wire.LastCompletionResult, decodedCompletion); err != nil {
		return fmt.Errorf("schedule: unmarshal last completion result: %w", err)
	}
	decodedFailure := &failurepb.Failure{}
	if err := unmarshalOptionalProtoJSON(wire.ContinuedFailure, decodedFailure); err != nil {
		return fmt.Errorf("schedule: unmarshal continued failure: %w", err)
	}

	lastProcessed, err := parseJSONTime(wire.LastProcessed)
	if err != nil {
		return fmt.Errorf("schedule: unmarshal last processed: %w", err)
	}
	var buffer []BufferedStart
	if wire.Buffer != nil {
		buffer = make([]BufferedStart, len(wire.Buffer))
	}
	for i, start := range wire.Buffer {
		nominal, err := parseJSONTime(start.Nominal)
		if err != nil {
			return fmt.Errorf("schedule: unmarshal buffer nominal time: %w", err)
		}
		actual, err := parseJSONTime(start.Actual)
		if err != nil {
			return fmt.Errorf("schedule: unmarshal buffer actual time: %w", err)
		}
		buffer[i] = BufferedStart{
			Nominal:       nominal,
			Actual:        actual,
			OverlapPolicy: start.OverlapPolicy,
			Manual:        start.Manual,
		}
	}

	var backfills []Backfill
	for _, b := range wire.Backfills {
		after, err := parseJSONTime(b.After)
		if err != nil {
			return fmt.Errorf("schedule: unmarshal backfill start: %w", err)
		}
		end, err := parseJSONTime(b.End)
		if err != nil {
			return fmt.Errorf("schedule: unmarshal backfill end: %w", err)
		}
		backfills = append(backfills, Backfill{After: after, End: end, OverlapPolicy: b.OverlapPolicy})
	}

	compiled, err := Compile(decodedSchedule.Spec)
	if err != nil {
		return fmt.Errorf("schedule: stored spec does not compile: %w", err)
	}
	if decodedSchedule.Policies == nil {
		decodedSchedule.Policies = &schedulepb.SchedulePolicies{}
	}
	if decodedSchedule.State == nil {
		decodedSchedule.State = &schedulepb.ScheduleState{}
	}

	var completion *commonpb.Payloads
	if !isNullProtoJSON(wire.LastCompletionResult) {
		completion = decodedCompletion
	}
	var failure *failurepb.Failure
	if !isNullProtoJSON(wire.ContinuedFailure) {
		failure = decodedFailure
	}

	*s = Scheduler{
		Namespace:            wire.Namespace,
		NamespaceID:          wire.NamespaceID,
		ID:                   wire.ID,
		Schedule:             decodedSchedule,
		Info:                 decodedInfo,
		LastProcessed:        lastProcessed,
		Buffer:               buffer,
		Backfills:            backfills,
		ConflictToken:        wire.ConflictToken,
		LastCompletionResult: completion,
		ContinuedFailure:     failure,
		spec:                 compiled,
	}
	return nil
}
