package temporalcompat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/retry"
)

// Every attempt of a Temporal activity is two romancy activities, called
// from the activity's goroutine with explicit IDs:
//
//	start:<scheduled event ID>:<attempt>  the attempt was handed to the worker
//	act:<scheduled event ID>:<attempt>    how the attempt ended
//
// A start without an act is an attempt that was in flight when its process
// stopped or lost the instance's lease. It times out as on a Temporal
// server, which cannot tell that the worker died: when its StartToClose
// timeout (or heartbeat or ScheduleToClose timeout) runs out. Until then the
// old worker may still run it: a process that lost the lease is not
// necessarily dead, and the SDK ends the attempt's context at StartToClose.

// attemptResult is how one attempt ended.
type attemptResult struct {
	Kind        string              `json:"kind"` // completed | failed | canceled | timed_out | not_started | abandoned
	Result      json.RawMessage     `json:"result,omitempty"`
	Failure     json.RawMessage     `json:"failure,omitempty"`
	Details     json.RawMessage     `json:"details,omitempty"`
	TimeoutType enumspb.TimeoutType `json:"timeout_type,omitempty"`
	Lost        bool                `json:"lost,omitempty"`
	Identity    string              `json:"identity,omitempty"`
	Heartbeat   json.RawMessage     `json:"heartbeat,omitempty"`
	EndedAt     time.Time           `json:"ended_at"`

	ack chan error // the worker's response, answered once this is recorded
}

type attemptStart struct {
	Attempt int32     `json:"attempt"`
	At      time.Time `json:"at"`
}

// finalOutcome is how the activity closed.
type finalOutcome struct {
	kind        string // completed | failed | timed_out | canceled; "" for not_started and abandoned
	attempt     int32
	last        attemptResult
	lastFailure *failurepb.Failure // the previous attempt's failure (ActivityTaskStarted.last_failure)
	failure     *failurepb.Failure
	retryState  enumspb.RetryState
}

var startMarker = romancy.DefineActivity("temporal_activity_start",
	func(_ context.Context, s attemptStart) (attemptStart, error) { return s, nil })

var notStartedDetails = func() *commonpb.Payloads {
	p, _ := converter.GetDefaultDataConverter().ToPayloads("ACTIVITY_ID_NOT_STARTED")
	return p
}()

func (r *run) startActivity(a *actState) {
	a.running = true
	r.live[a] = struct{}{}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fin, err := r.attempts(a)
		a.mu.Lock()
		a.finished = true
		a.mu.Unlock()
		select {
		case r.done <- actDone{a: a, fin: fin, err: err}:
		case <-r.closedCh:
		}
	}()
}

// cancelIfNotStarted is the server's check on a RequestCancelActivityTask
// command: an activity whose current attempt has not been handed to a
// worker is canceled at once and will not start.
func (a *actState) cancelIfNotStarted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.notStarted {
		return true
	}
	if a.finished {
		return false
	}
	if a.cur != nil && !a.curQ.remove(a.cur) {
		return false // a worker has it
	}
	a.notStarted = true
	a.signalCancel()
	return true
}

func (a *actState) isNotStarted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.notStarted
}

// setCurrent registers the attempt that is about to be queued; it fails if
// the activity was canceled before starting.
func (a *actState) setCurrent(it *atItem, q *queue[*atItem]) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if it != nil && a.notStarted {
		return false
	}
	a.cur, a.curQ = it, q
	return true
}

// attempts runs the attempts of one activity until it closes.
func (r *run) attempts(a *actState) (finalOutcome, error) {
	policy := a.attrs.GetRetryPolicy()
	scheduleToClose := a.attrs.GetScheduleToCloseTimeout().AsDuration()
	var prevFailure *failurepb.Failure
	var heartbeat *commonpb.Payloads
	notBefore := time.Time{}
	for n := int32(1); ; n++ {
		if err := r.waitRetry(a, notBefore); err != nil {
			return finalOutcome{}, err
		}
		if a.isNotStarted() {
			return finalOutcome{}, nil
		}
		res, err := r.attempt(a, n, heartbeat)
		if err != nil {
			return finalOutcome{}, err
		}
		if p := payloads(res.Heartbeat); p != nil {
			heartbeat = p
		}
		switch res.Kind {
		case "completed", "canceled":
			return finalOutcome{kind: res.Kind, attempt: n, last: res, lastFailure: prevFailure}, nil
		case "not_started":
			a.mu.Lock()
			a.notStarted = true
			a.mu.Unlock()
			return finalOutcome{}, nil
		case "abandoned":
			return finalOutcome{}, nil
		}
		fail := res.failure(heartbeat)
		state, again := retryDecision(policy, fail, n)
		next := res.EndedAt.Add(backoff(policy, n))
		switch {
		case res.Kind == "timed_out" && (res.TimeoutType == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START ||
			res.TimeoutType == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE):
			state, again = enumspb.RETRY_STATE_TIMEOUT, false
		case again && scheduleToClose > 0 && next.After(a.scheduledAt.Add(scheduleToClose)):
			state, again = enumspb.RETRY_STATE_TIMEOUT, false
		case again && a.cancelSeen():
			state, again = enumspb.RETRY_STATE_CANCEL_REQUESTED, false
		}
		if !again {
			if res.Kind == "timed_out" {
				fail.Cause = prevFailure
			}
			return finalOutcome{kind: res.Kind, attempt: n, last: res, lastFailure: prevFailure, failure: fail, retryState: state}, nil
		}
		r.log.Info("activity attempt failed: retrying", "activity", a.attrs.GetActivityType().GetName(), "attempt", n,
			"kind", res.Kind, "lost", res.Lost, "failure", fail.GetMessage(), "retry_in", time.Until(next).Round(time.Millisecond).String())
		prevFailure = fail
		notBefore = next
	}
}

func (a *actState) cancelSeen() bool {
	select {
	case <-a.cancelCh:
		return true
	default:
		return false
	}
}

// waitRetry waits for the retry backoff; a cancel request ends it.
func (r *run) waitRetry(a *actState, until time.Time) error {
	d := time.Until(until)
	if until.IsZero() || d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-a.cancelCh:
	case <-r.closedCh:
	case <-r.ctx.Done():
		return fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
	}
	return nil
}

// attempt runs attempt n, or returns how it ended if that is recorded.
func (r *run) attempt(a *actState, n int32, heartbeat *commonpb.Payloads) (attemptResult, error) {
	startID := fmt.Sprintf("start:%d:%d", a.sched, n)
	actID := fmt.Sprintf("act:%d:%d", a.sched, n)
	_, recorded := r.ctx.GetCachedResult(actID)
	raw, started := r.ctx.GetCachedResultRaw(startID)
	var start attemptStart
	if started {
		if err := json.Unmarshal(raw, &start); err != nil {
			return attemptResult{}, errHistory("%s: %v", startID, err)
		}
	} else {
		start = attemptStart{Attempt: n, At: time.Now().UTC()}
		if _, err := startMarker.Execute(r.ctx, start, romancy.WithActivityID(startID)); err != nil {
			return attemptResult{}, err
		}
	}
	lost := started && !recorded
	var ack chan error
	body := func(ctx context.Context, _ string) (attemptResult, error) {
		if lost {
			return r.lostAttempt(ctx, a, n, start.At, heartbeat)
		}
		res, err := r.runAttempt(ctx, a, n, heartbeat)
		ack = res.ack
		return res, err
	}
	act := romancy.DefineActivity("temporal_activity", body,
		romancy.WithTransactional[string, attemptResult](false),
		romancy.WithRetryPolicy[string, attemptResult](&retry.Policy{MaxAttempts: 1}))
	res, err := act.Execute(r.ctx, a.attrs.GetActivityType().GetName(), romancy.WithActivityID(actID))
	if ack != nil {
		ack <- err // the worker's Respond RPC returns now
	}
	if err != nil {
		return attemptResult{}, err
	}
	return res, nil
}

// lostAttempt waits for the deadline at which a Temporal server would time
// the lost attempt out, then times it out.
func (r *run) lostAttempt(ctx context.Context, a *actState, n int32, startedAt time.Time, heartbeat *commonpb.Payloads) (attemptResult, error) {
	attrs := a.attrs
	now := time.Now()
	deadline, tt := startedAt.Add(attrs.GetStartToCloseTimeout().AsDuration()), enumspb.TIMEOUT_TYPE_START_TO_CLOSE
	if hb := attrs.GetHeartbeatTimeout().AsDuration(); hb > 0 && now.Add(hb).Before(deadline) {
		// The last heartbeat is not known here, only that it came before now.
		deadline, tt = now.Add(hb), enumspb.TIMEOUT_TYPE_HEARTBEAT
	}
	if d := attrs.GetScheduleToCloseTimeout().AsDuration(); d > 0 && a.scheduledAt.Add(d).Before(deadline) {
		deadline, tt = a.scheduledAt.Add(d), enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE
	}
	r.log.Info("activity: attempt lost with its process; it times out as on a Temporal server",
		"activity", attrs.GetActivityType().GetName(), "attempt", n, "timeout", timeoutName(tt),
		"in", time.Until(deadline).Round(time.Millisecond).String())
	if d := time.Until(deadline); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.closedCh:
			if ctx.Err() != nil {
				return attemptResult{}, ctx.Err()
			}
			return attemptResult{Kind: "abandoned", EndedAt: time.Now().UTC()}, nil
		case <-ctx.Done():
			return attemptResult{}, ctx.Err()
		}
	}
	return attemptResult{Kind: "timed_out", TimeoutType: tt, Lost: true, Heartbeat: pj(heartbeat), EndedAt: time.Now().UTC()}, nil
}

// runAttempt hands the attempt to a worker and waits for it to end, as the
// server's activity timers do.
func (r *run) runAttempt(ctx context.Context, a *actState, n int32, heartbeat *commonpb.Payloads) (attemptResult, error) {
	attrs := a.attrs
	token := fmt.Sprintf(`{"k":"at","wf":%q,"run":%q,"s":%d,"a":%d,"n":%q}`, r.wfID, r.runID, a.sched, n, uuid.NewString()[:8])
	now := time.Now().UTC()
	it := &atItem{
		token: token, taken: make(chan struct{}), result: make(chan atResult), gone: make(chan struct{}),
		resp: &workflowservice.PollActivityTaskQueueResponse{
			TaskToken:                   []byte(token),
			WorkflowNamespace:           Namespace,
			WorkflowType:                r.attrs.GetWorkflowType(),
			WorkflowExecution:           &commonpb.WorkflowExecution{WorkflowId: r.wfID, RunId: r.runID},
			ActivityType:                attrs.GetActivityType(),
			ActivityId:                  attrs.GetActivityId(),
			Header:                      attrs.GetHeader(),
			Input:                       attrs.GetInput(),
			HeartbeatDetails:            heartbeat,
			ScheduledTime:               timestamppb.New(a.scheduledAt),
			CurrentAttemptScheduledTime: timestamppb.New(now),
			Attempt:                     n,
			ScheduleToCloseTimeout:      attrs.GetScheduleToCloseTimeout(),
			StartToCloseTimeout:         attrs.GetStartToCloseTimeout(),
			HeartbeatTimeout:            attrs.GetHeartbeatTimeout(),
			RetryPolicy:                 attrs.GetRetryPolicy(),
			Priority:                    attrs.GetPriority(),
		},
	}
	q := r.f.atQueue(attrs.GetTaskQueue().GetName())
	if !a.setCurrent(it, q) {
		return attemptResult{Kind: "not_started", EndedAt: now}, nil
	}
	defer a.setCurrent(nil, nil)
	r.f.addAT(it)
	defer r.f.dropAT(it)
	defer close(it.gone)
	q.push(it)
	defer q.remove(it)
	r.log.Info("activity: attempt handed to the worker", "activity", attrs.GetActivityType().GetName(), "id", attrs.GetActivityId(), "attempt", n)

	timedOut := func(tt enumspb.TimeoutType) (attemptResult, error) {
		identity, _, details := it.snapshot()
		return attemptResult{Kind: "timed_out", TimeoutType: tt, Identity: identity, Heartbeat: pj(firstNonNil(details, heartbeat)),
			EndedAt: time.Now().UTC()}, nil
	}
	var startToClose, scheduleToStart, scheduleToClose <-chan time.Time
	if d := attrs.GetScheduleToStartTimeout().AsDuration(); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		scheduleToStart = t.C
	}
	if d := attrs.GetScheduleToCloseTimeout().AsDuration(); d > 0 {
		t := time.NewTimer(time.Until(a.scheduledAt.Add(d)))
		defer t.Stop()
		scheduleToClose = t.C
	}
	hbTimeout := attrs.GetHeartbeatTimeout().AsDuration()
	tick := time.NewTicker(r.f.opts.PollInterval)
	defer tick.Stop()
	var startToCloseTimer *time.Timer
	defer func() {
		if startToCloseTimer != nil {
			startToCloseTimer.Stop()
		}
	}()
	taken, cancelCh := it.taken, a.cancelCh
	for {
		select {
		case <-taken:
			taken, scheduleToStart = nil, nil
			startToCloseTimer = time.NewTimer(attrs.GetStartToCloseTimeout().AsDuration())
			startToClose = startToCloseTimer.C
		case res := <-it.result:
			identity, _, details := it.snapshot()
			out := attemptResult{Identity: identity, Heartbeat: pj(firstNonNil(details, heartbeat)), EndedAt: time.Now().UTC(), ack: res.ack}
			switch {
			case res.completed != nil:
				out.Kind, out.Result = "completed", pj(res.completed.GetResult())
			case res.failed != nil:
				out.Kind, out.Failure = "failed", pj(res.failed.GetFailure())
				if d := res.failed.GetLastHeartbeatDetails(); d != nil {
					out.Heartbeat = pj(d)
				}
			case res.canceled != nil:
				out.Kind, out.Details = "canceled", pj(res.canceled.GetDetails())
			}
			return out, nil
		case <-startToClose:
			return timedOut(enumspb.TIMEOUT_TYPE_START_TO_CLOSE)
		case <-scheduleToStart:
			if q.remove(it) {
				return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START)
			}
		case <-scheduleToClose:
			return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE)
		case <-tick.C:
			if hbTimeout > 0 && taken == nil {
				if _, last, _ := it.snapshot(); time.Since(last) > hbTimeout {
					return timedOut(enumspb.TIMEOUT_TYPE_HEARTBEAT)
				}
			}
		case <-cancelCh:
			cancelCh = nil
			if a.isNotStarted() {
				return attemptResult{Kind: "not_started", EndedAt: time.Now().UTC()}, nil
			}
			// Started: the worker learns of the request from its next
			// heartbeat, as on a Temporal server.
			it.requestCancel()
			r.log.Info("activity: cancel requested; the next heartbeat reports it", "activity", attrs.GetActivityType().GetName())
		case <-r.closedCh:
			if ctx.Err() != nil {
				return attemptResult{}, ctx.Err()
			}
			// The execution closed while the attempt ran; the worker's late
			// response finds nothing (NotFound).
			return attemptResult{Kind: "abandoned", EndedAt: time.Now().UTC()}, nil
		case <-ctx.Done():
			// The run stops without an outcome; nothing is recorded.
			return attemptResult{}, ctx.Err()
		}
	}
}

func firstNonNil(ps ...*commonpb.Payloads) *commonpb.Payloads {
	for _, p := range ps {
		if p != nil {
			return p
		}
	}
	return nil
}

// failure is the attempt's failure as the server reports it.
func (res attemptResult) failure(heartbeat *commonpb.Payloads) *failurepb.Failure {
	if res.Kind == "timed_out" {
		tt := res.TimeoutType
		if tt == enumspb.TIMEOUT_TYPE_UNSPECIFIED {
			tt = enumspb.TIMEOUT_TYPE_START_TO_CLOSE
		}
		info := &failurepb.TimeoutFailureInfo{TimeoutType: tt}
		if tt != enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START {
			info.LastHeartbeatDetails = heartbeat
		}
		return &failurepb.Failure{
			Message:     fmt.Sprintf("activity %s timeout", timeoutName(tt)),
			Source:      "Server",
			FailureInfo: &failurepb.Failure_TimeoutFailureInfo{TimeoutFailureInfo: info},
		}
	}
	f := &failurepb.Failure{}
	if err := decodeInto(res.Failure, f); err != nil || res.Failure == nil {
		f = &failurepb.Failure{Message: "activity failed"}
	}
	return f
}

func timeoutName(t enumspb.TimeoutType) string {
	switch t {
	case enumspb.TIMEOUT_TYPE_START_TO_CLOSE:
		return "StartToClose"
	case enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START:
		return "ScheduleToStart"
	case enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE:
		return "ScheduleToClose"
	case enumspb.TIMEOUT_TYPE_HEARTBEAT:
		return "Heartbeat"
	}
	return t.String()
}

// retryDecision applies the activity's retry policy to a failed attempt.
func retryDecision(p *commonpb.RetryPolicy, f *failurepb.Failure, attempt int32) (enumspb.RetryState, bool) {
	if info := f.GetApplicationFailureInfo(); info != nil {
		if info.GetNonRetryable() || slices.Contains(p.GetNonRetryableErrorTypes(), info.GetType()) {
			return enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE, false
		}
	}
	if f.GetCanceledFailureInfo() != nil {
		return enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE, false
	}
	if m := p.GetMaximumAttempts(); m > 0 && attempt >= m {
		return enumspb.RETRY_STATE_MAXIMUM_ATTEMPTS_REACHED, false
	}
	return enumspb.RETRY_STATE_IN_PROGRESS, true
}

// backoff is the wait before the attempt after `attempt`.
func backoff(p *commonpb.RetryPolicy, attempt int32) time.Duration {
	initial := p.GetInitialInterval().AsDuration()
	if initial <= 0 {
		initial = time.Second
	}
	coef := p.GetBackoffCoefficient()
	if coef < 1 {
		coef = 2
	}
	maxI := p.GetMaximumInterval().AsDuration()
	if maxI <= 0 {
		maxI = 100 * initial
	}
	d := time.Duration(float64(initial) * math.Pow(coef, float64(attempt-1)))
	if d > maxI || d <= 0 {
		d = maxI
	}
	return d
}

// activityEvents are the inputs that close an activity: its started event
// (written when the last attempt ends, as the server does) and the close
// event. StartedEventId is filled in when the round gets its IDs.
func (r *run) activityEvents(a *actState, fin finalOutcome) []*historypb.HistoryEvent {
	t := fin.last.EndedAt
	if t.IsZero() {
		t = time.Now()
	}
	started := newEvent(t, &historypb.ActivityTaskStartedEventAttributes{
		ScheduledEventId: a.sched, Identity: fin.last.Identity, RequestId: uuid.NewString(),
		Attempt: fin.attempt, LastFailure: fin.lastFailure,
	})
	var closeAttrs proto.Message
	switch fin.kind {
	case "completed":
		closeAttrs = &historypb.ActivityTaskCompletedEventAttributes{
			Result: payloads(fin.last.Result), ScheduledEventId: a.sched, Identity: fin.last.Identity,
		}
	case "canceled":
		closeAttrs = &historypb.ActivityTaskCanceledEventAttributes{
			Details: payloads(fin.last.Details), LatestCancelRequestedEventId: a.cancelEventID,
			ScheduledEventId: a.sched, Identity: fin.last.Identity,
		}
	case "failed":
		closeAttrs = &historypb.ActivityTaskFailedEventAttributes{
			Failure: fin.failure, ScheduledEventId: a.sched, Identity: fin.last.Identity, RetryState: fin.retryState,
		}
	case "timed_out":
		closeAttrs = &historypb.ActivityTaskTimedOutEventAttributes{
			Failure: fin.failure, ScheduledEventId: a.sched, RetryState: fin.retryState,
		}
	default:
		return nil
	}
	closed := newEvent(t, closeAttrs)
	if fin.kind == "timed_out" && fin.last.TimeoutType == enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START {
		// Never handed to a worker: no started event.
		return []*historypb.HistoryEvent{closed}
	}
	return []*historypb.HistoryEvent{started, closed}
}
