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
	Identity    string              `json:"identity,omitempty"` // the worker that took the attempt
	// ClosedBy is the identity of the response that ended the attempt: its
	// close event's identity, on a Temporal server the responder's (a client
	// that completes an activity asynchronously, say), not the worker's.
	ClosedBy string `json:"closed_by,omitempty"`
	// Fabricated: a completion by ID took the attempt, which no worker had;
	// its started event has the request's identity and no request ID.
	Fabricated bool `json:"fabricated,omitempty"`
	// Stamp is the worker version of the worker's response that completed or
	// failed the attempt, which a Temporal server writes on the started
	// event it adds when the activity closes (addStartedEventForTransientActivity):
	// none for one that timed out or was canceled.
	Stamp     json.RawMessage `json:"stamp,omitempty"`
	Heartbeat json.RawMessage `json:"heartbeat,omitempty"`
	// HeartbeatAt is when the attempt last heartbeated: Heartbeat is that
	// heartbeat's details. Zero when the attempt did not heartbeat, and
	// Heartbeat is the details it was given.
	HeartbeatAt time.Time `json:"heartbeat_at,omitzero"`
	EndedAt     time.Time `json:"ended_at"`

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
	// counted: the worker's response was counted in localRun.outcomes
	// before it was answered (answerAttempt).
	counted bool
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
	// Before the worker that scheduled it hears back: a request by ID finds
	// the activity from now on.
	r.f.activityPending(r.wfID, r.runID, a)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fin, err := r.attempts(a)
		r.f.activityDone(r.wfID, r.runID, a)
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
	var prevFailure *failurepb.Failure
	var heartbeat *commonpb.Payloads
	notBefore := time.Time{}
	for n := int32(1); ; n++ {
		pre, err := r.waitRetry(a, notBefore, n, heartbeat)
		if err != nil {
			return finalOutcome{}, err
		}
		if pre == nil && a.isNotStarted() {
			return finalOutcome{}, nil
		}
		res, err := r.attempt(a, n, heartbeat, pre)
		if err != nil {
			return finalOutcome{}, err
		}
		heartbeat = res.heartbeat(heartbeat)
		switch res.Kind {
		case "completed", "canceled":
			counted := r.answerAttempt(res, true)
			return finalOutcome{kind: res.Kind, attempt: n, last: res, lastFailure: prevFailure, counted: counted}, nil
		case "not_started":
			r.answerAttempt(res, false)
			a.mu.Lock()
			a.notStarted = true
			a.mu.Unlock()
			return finalOutcome{}, nil
		case "abandoned":
			r.answerAttempt(res, false)
			return finalOutcome{}, nil
		}
		fail := res.failure(heartbeat)
		wait, state := activityRetry(a.attrs, a.scheduledAt, res.EndedAt, fail, n, a.cancelSeen())
		if state != enumspb.RETRY_STATE_IN_PROGRESS {
			if res.Kind == "timed_out" {
				if state == enumspb.RETRY_STATE_TIMEOUT {
					// The retry would come after the ScheduleToClose
					// timeout: a Temporal server reports that timeout.
					fail = timeoutFailure(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE, heartbeat)
				}
				fail.Cause = prevFailure
			}
			counted := r.answerAttempt(res, true)
			return finalOutcome{kind: res.Kind, attempt: n, last: res, lastFailure: prevFailure, failure: fail, retryState: state, counted: counted}, nil
		}
		r.answerAttempt(res, false) // a retry: the history does not change
		next := res.EndedAt.Add(wait)
		r.log.Info("activity attempt failed: retrying", "activity", a.attrs.GetActivityType().GetName(), "attempt", n,
			"kind", res.Kind, "lost", res.Lost, "failure", fail.GetMessage(), "retry_in", time.Until(next).Round(time.Millisecond).String())
		prevFailure = r.f.retriedFailure(res.retriedFailure(), r.log)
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

func attemptStartID(sched int64, n int32) string { return fmt.Sprintf("start:%d:%d", sched, n) }

// waitRetry waits for the retry backoff before attempt n; a cancel request
// ends it. Meanwhile the attempt waits where no worker polls: a completion
// by ID takes it (a Temporal server completes an activity waiting for its
// retry), and waitRetry returns it taken, for attempt to record.
func (r *run) waitRetry(a *actState, until time.Time, n int32, heartbeat *commonpb.Payloads) (*atItem, error) {
	d := time.Until(until)
	if until.IsZero() || d <= 0 {
		return nil, nil
	}
	if _, started := r.ctx.GetCachedResultRaw(attemptStartID(a.sched, n)); started {
		return nil, nil // replayed: the attempt began (a completion by ID took it)
	}
	q := newQueue[*atItem]()
	it := r.newAttemptItem(a, n, heartbeat, q)
	if !a.setCurrent(it, q) {
		return nil, nil // canceled before it started
	}
	r.f.addAT(it)
	q.push(it)
	t := time.NewTimer(d)
	defer t.Stop()
	var aborted error
	select {
	case <-t.C:
	case <-a.cancelCh:
	case <-r.closedCh:
	case <-it.taken:
	case <-r.ctx.Done():
		aborted = fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
	}
	if !q.remove(it) && !a.isNotStarted() && aborted == nil {
		// A completion by ID took the attempt (a cancel request that took
		// it first marked the activity not started).
		select {
		case <-it.taken:
			return it, nil
		case <-r.ctx.Done():
			aborted = fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
		}
	}
	a.setCurrent(nil, nil)
	r.f.dropAT(it)
	it.end()
	return nil, aborted
}

// attempt runs attempt n, or returns how it ended if that is recorded. pre
// is the attempt a completion by ID took while it waited for its retry
// (waitRetry); nil otherwise.
func (r *run) attempt(a *actState, n int32, heartbeat *commonpb.Payloads, pre *atItem) (attemptResult, error) {
	if pre != nil {
		defer pre.end() // runAttempt's, unless the attempt fails before it
	}
	startID := attemptStartID(a.sched, n)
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
		res, err := r.runAttempt(ctx, a, n, heartbeat, pre)
		ack = res.ack
		if err == nil && r.f.beforeAttemptRecorded != nil {
			r.f.beforeAttemptRecorded(a.attrs.GetActivityId(), n)
		}
		return res, err
	}
	act := romancy.DefineActivity("temporal_activity", body,
		romancy.WithTransactional[string, attemptResult](false),
		romancy.WithRetryPolicy[string, attemptResult](&retry.Policy{MaxAttempts: 1}))
	res, err := act.Execute(r.ctx, a.attrs.GetActivityType().GetName(), romancy.WithActivityID(actID))
	if err != nil {
		if ack != nil {
			ack <- err // the worker's Respond RPC returns now
		}
		return attemptResult{}, err
	}
	res.ack = ack // attempts answers it (answerAttempt)
	return res, nil
}

// answerAttempt answers the worker's response that ended an attempt, which
// is recorded now. When the outcome closes the activity, a Temporal server
// has written its events before it answers: the outcome is counted first
// (localRun.outcomes), and a history read that starts once the worker's
// RPC returned waits for the driver to take it in (awaitSettled).
func (r *run) answerAttempt(res attemptResult, closes bool) (counted bool) {
	if res.ack == nil {
		return false
	}
	if closes && r.local != nil {
		r.local.outcomes.Add(1)
		counted = true
	}
	res.ack <- nil // the worker's Respond RPC returns now
	return counted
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

// newAttemptItem is attempt n of an activity, to wait in q.
func (r *run) newAttemptItem(a *actState, n int32, heartbeat *commonpb.Payloads, q *queue[*atItem]) *atItem {
	attrs := a.attrs
	token := fmt.Sprintf(`{"k":"at","wf":%q,"run":%q,"s":%d,"a":%d,"n":%q}`, r.wfID, r.runID, a.sched, n, uuid.NewString()[:8])
	return &atItem{
		token: token, q: q, taken: make(chan struct{}), result: make(chan atResult), gone: make(chan struct{}),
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
			CurrentAttemptScheduledTime: timestamppb.New(time.Now().UTC()),
			Attempt:                     n,
			ScheduleToCloseTimeout:      attrs.GetScheduleToCloseTimeout(),
			StartToCloseTimeout:         attrs.GetStartToCloseTimeout(),
			HeartbeatTimeout:            attrs.GetHeartbeatTimeout(),
			RetryPolicy:                 attrs.GetRetryPolicy(),
			Priority:                    attrs.GetPriority(),
		},
	}
}

// runAttempt hands the attempt to a worker and waits for it to end, as the
// server's activity timers do.
func (r *run) runAttempt(ctx context.Context, a *actState, n int32, heartbeat *commonpb.Payloads, pre *atItem) (res attemptResult, err error) {
	attrs := a.attrs
	q := r.f.atQueue(attrs.GetTaskQueue().GetName())
	it := pre
	if it == nil {
		it = r.newAttemptItem(a, n, heartbeat, q)
		if !a.setCurrent(it, q) {
			return attemptResult{Kind: "not_started", EndedAt: time.Now().UTC()}, nil
		}
	} else {
		a.setCurrent(it, q) // taken: a cancel request finds a started attempt
	}
	defer a.setCurrent(nil, nil)
	// A response finds nothing once the attempt ends, then its waiters
	// (claimActivityByID) look again.
	defer it.end()
	defer r.f.dropAT(it)
	if pre == nil {
		r.f.addAT(it)
		q.push(it)
		defer q.remove(it)
		r.log.Info("activity: attempt handed to the worker", "activity", attrs.GetActivityType().GetName(), "id", attrs.GetActivityId(), "attempt", n)
	} else {
		r.log.Info("activity: attempt taken by a completion by ID while it waited for its retry",
			"activity", attrs.GetActivityType().GetName(), "id", attrs.GetActivityId(), "attempt", n)
	}
	// Before the attempt leaves the lookups: the pending view finds how it
	// ended until the run recorded it (localRun.ended).
	defer func() {
		if err == nil && r.local != nil {
			r.local.attemptEnded(a.sched, n, res)
		}
	}()

	// ended completes how the attempt ended: the worker that took it, and
	// its heartbeat, as a Temporal server keeps it: the last one of the
	// attempt, else the one the attempt was given.
	ended := func(out attemptResult) attemptResult {
		out.Identity, _, _ = it.snapshot()
		out.Fabricated = it.isFabricated()
		out.EndedAt = time.Now().UTC()
		if at, details := it.heartbeat(); !at.IsZero() {
			out.Heartbeat, out.HeartbeatAt = pj(details), at
		} else {
			out.Heartbeat = pj(heartbeat)
		}
		return out
	}
	timedOut := func(tt enumspb.TimeoutType) (attemptResult, error) {
		return ended(attemptResult{Kind: "timed_out", TimeoutType: tt}), nil
	}
	// The deadlines of the timers: when two are due as the attempt looks, a
	// Temporal server's timer queue times it out on the earlier one.
	var startToClose, scheduleToStart, scheduleToClose <-chan time.Time
	var startToCloseAt, scheduleToStartAt, scheduleToCloseAt time.Time
	earlier := func(at, than time.Time) bool { return !at.IsZero() && at.Before(than) && !time.Now().Before(at) }
	if d := attrs.GetScheduleToStartTimeout().AsDuration(); d > 0 {
		scheduleToStartAt = time.Now().Add(d)
		t := time.NewTimer(d)
		defer t.Stop()
		scheduleToStart = t.C
	}
	if d := attrs.GetScheduleToCloseTimeout().AsDuration(); d > 0 {
		scheduleToCloseAt = a.scheduledAt.Add(d)
		t := time.NewTimer(time.Until(scheduleToCloseAt))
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
			startToCloseAt = time.Now().Add(attrs.GetStartToCloseTimeout().AsDuration())
			startToCloseTimer = time.NewTimer(attrs.GetStartToCloseTimeout().AsDuration())
			startToClose = startToCloseTimer.C
		case res := <-it.result:
			out := ended(attemptResult{ack: res.ack})
			switch {
			case res.completed != nil:
				out.Kind, out.Result, out.ClosedBy = "completed", pj(res.completed.GetResult()), res.completed.GetIdentity()
				out.Stamp = pj(res.completed.GetWorkerVersion()) //nolint:staticcheck // as the server
			case res.failed != nil:
				out.Kind, out.Failure, out.ClosedBy = "failed", pj(res.failed.GetFailure()), res.failed.GetIdentity()
				out.Stamp = pj(res.failed.GetWorkerVersion()) //nolint:staticcheck // as the server
				if d := res.failed.GetLastHeartbeatDetails(); d != nil {
					// As a heartbeat, on a Temporal server.
					out.Heartbeat, out.HeartbeatAt = pj(d), out.EndedAt
				}
			case res.canceled != nil:
				out.Kind, out.Details, out.ClosedBy = "canceled", pj(res.canceled.GetDetails()), res.canceled.GetIdentity()
			}
			return out, nil
		case <-startToClose:
			if earlier(scheduleToCloseAt, startToCloseAt) {
				return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE)
			}
			return timedOut(enumspb.TIMEOUT_TYPE_START_TO_CLOSE)
		case <-scheduleToStart:
			if q.remove(it) {
				if earlier(scheduleToCloseAt, scheduleToStartAt) {
					return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE)
				}
				return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START)
			}
		case <-scheduleToClose:
			switch {
			case earlier(startToCloseAt, scheduleToCloseAt):
				return timedOut(enumspb.TIMEOUT_TYPE_START_TO_CLOSE)
			case scheduleToStart != nil && earlier(scheduleToStartAt, scheduleToCloseAt) && q.remove(it):
				return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START)
			}
			return timedOut(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE)
		case <-tick.C:
			if hbTimeout > 0 && taken == nil {
				if _, _, last := it.snapshot(); time.Since(last) > hbTimeout {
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

// heartbeat is the activity's last heartbeat details after the attempt,
// given the ones before it.
func (res attemptResult) heartbeat(before *commonpb.Payloads) *commonpb.Payloads {
	if !res.HeartbeatAt.IsZero() || res.Heartbeat != nil {
		return payloads(res.Heartbeat)
	}
	return before
}

// timeoutFailure is a Temporal server's failure for an activity timeout,
// with the activity's last heartbeat details.
func timeoutFailure(tt enumspb.TimeoutType, heartbeat *commonpb.Payloads) *failurepb.Failure {
	return &failurepb.Failure{
		Message: fmt.Sprintf("activity %s timeout", timeoutName(tt)),
		Source:  "Server",
		FailureInfo: &failurepb.Failure_TimeoutFailureInfo{TimeoutFailureInfo: &failurepb.TimeoutFailureInfo{
			TimeoutType: tt, LastHeartbeatDetails: heartbeat,
		}},
	}
}

// failure is the attempt's failure as the server reports it.
func (res attemptResult) failure(heartbeat *commonpb.Payloads) *failurepb.Failure {
	if res.Kind == "timed_out" {
		tt := res.TimeoutType
		if tt == enumspb.TIMEOUT_TYPE_UNSPECIFIED {
			tt = enumspb.TIMEOUT_TYPE_START_TO_CLOSE
		}
		return timeoutFailure(tt, heartbeat)
	}
	f := &failurepb.Failure{}
	if err := decodeInto(res.Failure, f); err != nil || res.Failure == nil {
		f = &failurepb.Failure{Message: "activity failed"}
	}
	return f
}

// retriedFailure is the failure a Temporal server keeps as the activity's
// last failure when it retries the attempt (RetryLastFailure), which the
// next attempt's started event and DescribeWorkflowExecution report: a
// timeout's has no heartbeat details, which the server adds only to a
// timed-out event.
func (res attemptResult) retriedFailure() *failurepb.Failure {
	return res.failure(nil)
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

// timeoutFailureTypePrefix names a timeout among a retry policy's
// non-retryable error types ("TemporalTimeout:StartToClose").
const timeoutFailureTypePrefix = "TemporalTimeout:"

// retryable is a Temporal server's isRetryable: whether a retry policy
// with these non-retryable error types retries a failure.
func retryable(f *failurepb.Failure, nonRetryable []string) bool {
	switch {
	case f == nil:
		return true
	case f.GetTerminatedFailureInfo() != nil || f.GetCanceledFailureInfo() != nil:
		return false
	case f.GetTimeoutFailureInfo() != nil:
		tt := f.GetTimeoutFailureInfo().GetTimeoutType()
		if tt == enumspb.TIMEOUT_TYPE_START_TO_CLOSE || tt == enumspb.TIMEOUT_TYPE_HEARTBEAT {
			return !slices.Contains(nonRetryable, timeoutFailureTypePrefix+tt.String())
		}
		return false
	case f.GetServerFailureInfo() != nil:
		return !f.GetServerFailureInfo().GetNonRetryable()
	case f.GetApplicationFailureInfo() != nil:
		info := f.GetApplicationFailureInfo()
		return !info.GetNonRetryable() && !slices.Contains(nonRetryable, info.GetType())
	}
	return true
}

// exponentialBackoff is a Temporal server's ExponentialBackoffAlgorithm:
// the wait after an attempt, before the maximum interval applies.
func exponentialBackoff(p *commonpb.RetryPolicy) func(attempt int32) time.Duration {
	return func(attempt int32) time.Duration {
		return time.Duration(int64(float64(p.GetInitialInterval().AsDuration().Nanoseconds()) *
			math.Pow(p.GetBackoffCoefficient(), float64(attempt-1))))
	}
}

// nextBackoff is a Temporal server's nextBackoffInterval: the wait after
// attempt, and the retry state; a state other than IN_PROGRESS ends the
// retries. A zero expiration never ends them.
func nextBackoff(now time.Time, attempt, maxAttempts int32, maxInterval time.Duration, expiration time.Time,
	interval func(int32) time.Duration) (time.Duration, enumspb.RetryState) {
	attempt = max(attempt, 1)
	if maxAttempts > 0 && attempt >= maxAttempts {
		return 0, enumspb.RETRY_STATE_MAXIMUM_ATTEMPTS_REACHED
	}
	d := interval(attempt)
	if maxInterval == 0 && d <= 0 {
		return 0, enumspb.RETRY_STATE_TIMEOUT
	}
	if maxInterval != 0 && (d <= 0 || d > maxInterval) {
		d = maxInterval
	}
	if !expiration.IsZero() && now.Add(d).After(expiration) {
		return 0, enumspb.RETRY_STATE_TIMEOUT
	}
	return d, enumspb.RETRY_STATE_IN_PROGRESS
}

// activityRetry is a Temporal server's RetryActivity: the wait before the
// attempt after attempt n of an activity, which failed with f at endedAt,
// and the retry state. The ScheduleToClose timeout bounds the retries.
func activityRetry(attrs *historypb.ActivityTaskScheduledEventAttributes, scheduledAt, endedAt time.Time,
	f *failurepb.Failure, n int32, cancelRequested bool) (time.Duration, enumspb.RetryState) {
	p := attrs.GetRetryPolicy()
	if cancelRequested {
		return 0, enumspb.RETRY_STATE_CANCEL_REQUESTED
	}
	if !retryable(f, p.GetNonRetryableErrorTypes()) {
		return 0, enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE
	}
	var expiration time.Time
	if d := attrs.GetScheduleToCloseTimeout().AsDuration(); d > 0 {
		expiration = scheduledAt.Add(d)
	}
	maxInterval, interval := p.GetMaximumInterval().AsDuration(), exponentialBackoff(p)
	if d := f.GetApplicationFailureInfo().GetNextRetryDelay(); d != nil {
		// The delay the worker asks for replaces the interval and its
		// maximum.
		maxInterval, interval = d.AsDuration(), func(int32) time.Duration { return d.AsDuration() }
	}
	return nextBackoff(endedAt, n, p.GetMaximumAttempts(), maxInterval, expiration, interval)
}

// workflowRetry is a Temporal server's getBackoffInterval for a workflow:
// the wait before the run after attempt, which failed with f, and the
// retry state. The execution timeout's expiration bounds the retries.
func workflowRetry(p *commonpb.RetryPolicy, f *failurepb.Failure, attempt int32, now, expiration time.Time) (time.Duration, enumspb.RetryState) {
	if !retryable(f, p.GetNonRetryableErrorTypes()) {
		return 0, enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE
	}
	interval := exponentialBackoff(p)
	if d := f.GetApplicationFailureInfo().GetNextRetryDelay(); d != nil {
		// The delay the workflow asks for replaces the interval, up to
		// the maximum.
		interval = func(int32) time.Duration { return d.AsDuration() }
	}
	return nextBackoff(now, attempt, p.GetMaximumAttempts(), p.GetMaximumInterval().AsDuration(), expiration, interval)
}

// activityEvents are the inputs that close an activity: its started event
// (written when the last attempt ends, as the server does) and the close
// event. StartedEventId is filled in when the round gets its IDs.
func (r *run) activityEvents(a *actState, fin finalOutcome) []*historypb.HistoryEvent {
	t := fin.last.EndedAt
	if t.IsZero() {
		t = time.Now()
	}
	requestID := uuid.NewString()
	if fin.last.Fabricated {
		requestID = "" // as the server's RespondActivityTaskCompletedById
	}
	var stamp *commonpb.WorkerVersionStamp
	if len(fin.last.Stamp) > 0 {
		stamp = &commonpb.WorkerVersionStamp{}
		if err := decodeInto(fin.last.Stamp, stamp); err != nil {
			stamp = nil
		}
	}
	started := newEvent(t, &historypb.ActivityTaskStartedEventAttributes{
		ScheduledEventId: a.sched, Identity: fin.last.Identity, RequestId: requestID,
		Attempt: fin.attempt, LastFailure: fin.lastFailure,
		WorkerVersion: stamp, //nolint:staticcheck // as the server
	})
	var closeAttrs proto.Message
	switch fin.kind {
	case "completed":
		closeAttrs = &historypb.ActivityTaskCompletedEventAttributes{
			Result: payloads(fin.last.Result), ScheduledEventId: a.sched, Identity: fin.last.ClosedBy,
		}
	case "canceled":
		closeAttrs = &historypb.ActivityTaskCanceledEventAttributes{
			Details: payloads(fin.last.Details), LatestCancelRequestedEventId: a.cancelEventID,
			ScheduledEventId: a.sched, Identity: fin.last.ClosedBy,
		}
	case "failed":
		closeAttrs = &historypb.ActivityTaskFailedEventAttributes{
			Failure: fin.failure, ScheduledEventId: a.sched, Identity: fin.last.ClosedBy, RetryState: fin.retryState,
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
