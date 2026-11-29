package temporalcompat

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	activitypb "go.temporal.io/api/activity/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/internal/storage"
)

// activityAttempts are the recorded attempts of one activity of a run
// (activity.go): the attempts the run queued, and how each ended. The
// results stay encoded until an open activity needs them.
type activityAttempts struct {
	queued  map[int32]bool
	results map[int32][]byte
}

// attemptRow parses the activity ID of an attempt's record,
// start:<scheduled event ID>:<attempt> or act:<scheduled event ID>:<attempt>.
func attemptRow(activityID string) (kind string, sched int64, n int32, ok bool) {
	kind, rest, found := strings.Cut(activityID, ":")
	if !found || (kind != "start" && kind != "act") {
		return "", 0, 0, false
	}
	s, a, found := strings.Cut(rest, ":")
	if !found {
		return "", 0, 0, false
	}
	sched, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return "", 0, 0, false
	}
	attempt, err := strconv.ParseInt(a, 10, 32)
	if err != nil {
		return "", 0, 0, false
	}
	return kind, sched, int32(attempt), true
}

// addAttempt adds a history row to the view's attempts if it records one.
func (v *execView) addAttempt(row *storage.HistoryEvent) {
	kind, sched, n, ok := attemptRow(row.ActivityID)
	if !ok || row.EventType != storage.HistoryActivityCompleted {
		return
	}
	if v.attempts == nil {
		v.attempts = map[int64]*activityAttempts{}
	}
	at := v.attempts[sched]
	if at == nil {
		at = &activityAttempts{queued: map[int32]bool{}, results: map[int32][]byte{}}
		v.attempts[sched] = at
	}
	if kind == "start" {
		at.queued[n] = true
	} else {
		at.results[n] = row.EventData
	}
}

// result is how attempt n ended, if it did.
func (at *activityAttempts) result(n int32) (attemptResult, bool, error) {
	var res attemptResult
	if at == nil {
		return res, false, nil
	}
	raw, ok := at.results[n]
	if !ok {
		return res, false, nil
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, false, errHistory("act:%d: %v", n, err)
	}
	return res, true, nil
}

// pendingActivities are the run's open activities as a Temporal server's
// DescribeWorkflowExecution reports them (GetPendingActivityInfo), in
// schedule order: the attempt, its state, the retry and the last
// heartbeat, from the attempts the run recorded and the attempt in flight.
// An activity whose last attempt ended it is not pending: a server removes
// it in the transaction that ends the attempt, and the run records its
// close event in its next round.
//
// The attempt in flight is looked up in this process: Describe served by
// another process reports a started attempt as scheduled.
func (f *Frontend) pendingActivities(v *execView, now time.Time) ([]*workflowpb.PendingActivityInfo, error) {
	type open struct {
		scheduled       *historypb.HistoryEvent
		cancelRequested bool
	}
	var order []int64
	opened := map[int64]*open{}
	for _, e := range v.events {
		if e.GetActivityTaskScheduledEventAttributes() != nil {
			opened[e.EventId] = &open{scheduled: e}
			order = append(order, e.EventId)
			continue
		}
		s := activityScheduledID(e)
		switch {
		case s == 0 || opened[s] == nil:
		case e.EventType == enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED:
			opened[s].cancelRequested = true
		case e.EventType != enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
			delete(opened, s)
		}
	}
	var out []*workflowpb.PendingActivityInfo
	for _, s := range order {
		o := opened[s]
		if o == nil {
			continue
		}
		p, err := f.pendingActivity(v, o.scheduled, o.cancelRequested, now)
		if err != nil {
			return nil, fmt.Errorf("activity %d of %s: %w", s, v.in.RunID, err)
		}
		if p != nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// pendingActivity is one open activity as a server's activity info has it,
// or nil when its last attempt ended it.
func (f *Frontend) pendingActivity(v *execView, e *historypb.HistoryEvent, cancelRequested bool, now time.Time) (*workflowpb.PendingActivityInfo, error) {
	a := e.GetActivityTaskScheduledEventAttributes()
	policy := a.GetRetryPolicy()
	scheduledAt := e.GetEventTime().AsTime()
	if v.in.Reset != nil && scheduledAt.Before(v.in.StartTime) {
		// Pending at the reset point: scheduled again at the reset, as on a
		// Temporal server (failInflightActivity).
		scheduledAt = v.in.StartTime
	}
	p := &workflowpb.PendingActivityInfo{
		ActivityId: a.GetActivityId(), ActivityType: a.GetActivityType(), Priority: a.GetPriority(),
		MaximumAttempts: policy.GetMaximumAttempts(),
		ActivityOptions: &activitypb.ActivityOptions{
			TaskQueue:              &taskqueuepb.TaskQueue{Name: a.GetTaskQueue().GetName(), NormalName: a.GetTaskQueue().GetName()},
			ScheduleToCloseTimeout: a.GetScheduleToCloseTimeout(),
			ScheduleToStartTimeout: a.GetScheduleToStartTimeout(),
			StartToCloseTimeout:    a.GetStartToCloseTimeout(),
			HeartbeatTimeout:       a.GetHeartbeatTimeout(),
			RetryPolicy: &commonpb.RetryPolicy{
				InitialInterval: policy.GetInitialInterval(), BackoffCoefficient: policy.GetBackoffCoefficient(),
				MaximumInterval: policy.GetMaximumInterval(), MaximumAttempts: policy.GetMaximumAttempts(),
			},
		},
	}
	if d := a.GetScheduleToCloseTimeout().AsDuration(); d > 0 {
		p.ExpirationTime = timestamppb.New(scheduledAt.Add(d))
	}

	// The attempts that ended, as the server's activity info keeps them
	// across retries: the worker of the last one, the last heartbeat, the
	// failure that was retried, and when a worker last reported a failure
	// (a timeout does not set that time).
	var (
		heartbeat     *commonpb.Payloads
		heartbeatAt   time.Time
		lastFailure   *failurepb.Failure
		lastCompleted time.Time
		identity      string
	)
	rec := v.attempts[e.EventId]
	lr := f.local(v.in.RunID)
	scheduled := scheduledAt
	n := int32(1)
	for ; ; n++ {
		res, ok, err := rec.result(n)
		if err != nil {
			return nil, err
		}
		if !ok {
			// An attempt of this process that ended and that the run is
			// recording, as the server's activity info has it.
			if res, ok = lr.endedAttempt(e.EventId, n); !ok {
				break
			}
		}
		if res.Identity != "" {
			identity = res.Identity
		}
		heartbeat = res.heartbeat(heartbeat)
		if !res.HeartbeatAt.IsZero() {
			heartbeatAt = res.HeartbeatAt
		}
		switch res.Kind {
		case "completed", "canceled", "not_started", "abandoned":
			return nil, nil
		}
		// A later attempt shows that this one was retried; otherwise the
		// retry rules tell whether it ended the activity, as in attempts.
		retried := rec != nil && rec.queued[n+1]
		wait, state := activityRetry(a, scheduledAt, res.EndedAt, res.failure(heartbeat), n, cancelRequested && !retried)
		if state != enumspb.RETRY_STATE_IN_PROGRESS && !retried {
			return nil, nil
		}
		lastFailure = f.retriedFailure(res.retriedFailure(), nil)
		if res.Kind == "failed" {
			lastCompleted = res.EndedAt
		}
		scheduled = res.EndedAt.Add(wait)
	}
	p.Attempt = n
	p.ScheduledTime = timestamppb.New(scheduled)
	p.LastFailure = lastFailure
	if !lastCompleted.IsZero() {
		p.LastAttemptCompleteTime = timestamppb.New(lastCompleted)
	}

	p.State = enumspb.PENDING_ACTIVITY_STATE_SCHEDULED
	if it := f.lookupATByID(v.in.WorkflowID, v.in.RunID, a.GetActivityId()); it != nil && it.resp.GetAttempt() == n {
		if _, startedAt, _ := it.snapshot(); !startedAt.IsZero() {
			p.State = enumspb.PENDING_ACTIVITY_STATE_STARTED
			p.LastStartedTime = timestamppb.New(startedAt)
			identity = it.lastWorker()
		}
		if at, details := it.heartbeat(); !at.IsZero() {
			heartbeat, heartbeatAt = details, at
		}
	}
	if cancelRequested {
		p.State = enumspb.PENDING_ACTIVITY_STATE_CANCEL_REQUESTED
	}
	p.LastWorkerIdentity = identity
	if !heartbeatAt.IsZero() {
		p.LastHeartbeatTime = timestamppb.New(heartbeatAt)
		p.HeartbeatDetails = heartbeat
	}
	if p.State == enumspb.PENDING_ACTIVITY_STATE_SCHEDULED {
		if now.Before(scheduled) {
			// Waiting for the retry. As on a server, the interval runs from
			// the last failure a worker reported: after a timeout, from no
			// time at all (1970).
			p.NextAttemptScheduleTime = p.ScheduledTime
			p.CurrentRetryInterval = durationpb.New(scheduled.Sub(p.LastAttemptCompleteTime.AsTime()))
		} else {
			// The server's interval for this attempt, without the maximum.
			p.CurrentRetryInterval = durationpb.New(exponentialBackoff(policy)(n))
		}
	}
	return p, nil
}
