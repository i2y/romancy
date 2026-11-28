package temporalcompat

import (
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// The run that follows a closing one: continue-as-new, a retry under the
// workflow's retry policy, the next run of a cron schedule. It is created
// in the transaction that records the closing round (recordRound), so a
// close and its successor are never apart.

type closeKind int

const (
	closeCompleted closeKind = iota
	closeFailed
	closeTimedOut
)

// successor decides what follows a run that completed, failed or timed out
// (its run timeout): a retry when the retry policy allows one, else the
// next cron run, else nothing. state is the close event's retry state.
func (r *run) successor(kind closeKind, failure *failurepb.Failure, result *commonpb.Payloads, now time.Time) (next *StartInput, state enumspb.RetryState) {
	state = enumspb.RETRY_STATE_RETRY_POLICY_NOT_SET
	if p := r.attrs.GetRetryPolicy(); p != nil && kind != closeCompleted {
		retried := failure
		if kind == closeTimedOut { // as the server's NewTimeoutFailure
			retried = &failurepb.Failure{
				Message: "workflow timeout",
				Source:  "Server",
				FailureInfo: &failurepb.Failure_TimeoutFailureInfo{TimeoutFailureInfo: &failurepb.TimeoutFailureInfo{
					TimeoutType: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
				}},
			}
		}
		var expiration time.Time // none: a nil timestamp is 1970, not zero
		if e := r.attrs.GetWorkflowExecutionExpirationTime(); e != nil {
			expiration = e.AsTime()
		}
		var wait time.Duration
		wait, state = workflowRetry(p, retried, r.attrs.GetAttempt(), now, expiration)
		if state == enumspb.RETRY_STATE_IN_PROGRESS {
			attrs := r.nextAttrs(enumspb.CONTINUE_AS_NEW_INITIATOR_RETRY, r.minBackoff(wait, now))
			attrs.Attempt = r.attrs.GetAttempt() + 1
			attrs.ContinuedFailure = retried
			attrs.LastCompletionResult = r.attrs.GetLastCompletionResult()
			return r.nextInput(attrs, now), state
		}
	}
	if cs := r.attrs.GetCronSchedule(); cs != "" {
		// As on a Temporal server (GetCronBackoffDuration), from the run's
		// execution time.
		wait, err := cronBackoff(cs, r.executionTime(), now)
		if err != nil {
			r.log.Warn("cron schedule: no next run", "schedule", cs, "error", err)
			return nil, state
		}
		attrs := r.nextAttrs(enumspb.CONTINUE_AS_NEW_INITIATOR_CRON_SCHEDULE, r.minBackoff(wait, now))
		if kind == closeCompleted {
			attrs.LastCompletionResult = result
		} else {
			attrs.LastCompletionResult = r.attrs.GetLastCompletionResult()
			attrs.ContinuedFailure = failure
		}
		return r.nextInput(attrs, now), state
	}
	return nil, state
}

// continueAsNew is the run a ContinueAsNewWorkflowExecution command starts.
// What the command leaves out comes from the current run: the type, the
// task queue, the timeouts, the retry policy, the cron schedule, and the
// memo and search attributes as they are now.
func (r *run) continueAsNew(a *commandpb.ContinueAsNewWorkflowExecutionCommandAttributes, now time.Time) (*StartInput, *historypb.WorkflowExecutionStartedEventAttributes) {
	attrs := r.nextAttrs(enumspb.CONTINUE_AS_NEW_INITIATOR_WORKFLOW, r.minBackoff(a.GetBackoffStartInterval().AsDuration(), now))
	if a.GetInitiator() != enumspb.CONTINUE_AS_NEW_INITIATOR_UNSPECIFIED {
		attrs.Initiator = a.GetInitiator()
	}
	if a.GetWorkflowType().GetName() != "" {
		attrs.WorkflowType = a.GetWorkflowType()
	}
	if q := a.GetTaskQueue().GetName(); q != "" {
		attrs.TaskQueue = &taskqueuepb.TaskQueue{Name: q, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
	}
	attrs.Input, attrs.Header = a.GetInput(), a.GetHeader()
	if d := a.GetWorkflowRunTimeout(); d.AsDuration() > 0 {
		attrs.WorkflowRunTimeout = d
	}
	if d := a.GetWorkflowTaskTimeout(); d.AsDuration() > 0 {
		attrs.WorkflowTaskTimeout = d
	}
	if p := a.GetRetryPolicy(); p != nil {
		// The command validator normalized the policy in place, as the
		// server's ValidateContinueAsNewWorkflowExecutionAttributes does.
		attrs.RetryPolicy = p
	}
	if cs := a.GetCronSchedule(); cs != "" {
		attrs.CronSchedule = cs
	}
	if m := a.GetMemo(); m != nil {
		attrs.Memo = m
	}
	if sa := a.GetSearchAttributes(); sa != nil {
		attrs.SearchAttributes = sa
	}
	attrs.LastCompletionResult, attrs.ContinuedFailure = a.GetLastCompletionResult(), a.GetFailure()
	return r.nextInput(attrs, now), attrs
}

// nextAttrs are the started attributes a successor inherits.
func (r *run) nextAttrs(init enumspb.ContinueAsNewInitiator, wait time.Duration) *historypb.WorkflowExecutionStartedEventAttributes {
	cur := r.attrs
	sa, memo := attributesOf(r.history)
	next := &historypb.WorkflowExecutionStartedEventAttributes{
		WorkflowId: r.wfID, WorkflowType: cur.GetWorkflowType(), TaskQueue: cur.GetTaskQueue(),
		Input: cur.GetInput(), Header: cur.GetHeader(),
		WorkflowExecutionTimeout: cur.GetWorkflowExecutionTimeout(), WorkflowRunTimeout: cur.GetWorkflowRunTimeout(),
		WorkflowTaskTimeout:     cur.GetWorkflowTaskTimeout(),
		ParentWorkflowNamespace: cur.GetParentWorkflowNamespace(), ParentWorkflowNamespaceId: cur.GetParentWorkflowNamespaceId(),
		ParentWorkflowExecution: cur.GetParentWorkflowExecution(), ParentInitiatedEventId: cur.GetParentInitiatedEventId(),
		RootWorkflowExecution:   cur.GetRootWorkflowExecution(),
		ContinuedExecutionRunId: r.runID, Initiator: init,
		FirstExecutionRunId: cur.GetFirstExecutionRunId(), Identity: cur.GetIdentity(),
		RetryPolicy: cur.GetRetryPolicy(), Attempt: 1,
		// The execution timeout spans the chain: every successor keeps
		// the expiration time.
		WorkflowExecutionExpirationTime: cur.GetWorkflowExecutionExpirationTime(),
		CronSchedule:                    cur.GetCronSchedule(),
		Priority:                        cur.GetPriority(),
	}
	if wait > 0 {
		next.FirstWorkflowTaskBackoff = durationpb.New(wait)
	}
	if len(sa.GetIndexedFields()) > 0 {
		next.SearchAttributes = sa
	}
	if len(memo.GetFields()) > 0 {
		next.Memo = memo
	}
	return next
}

func (r *run) nextInput(attrs *historypb.WorkflowExecutionStartedEventAttributes, now time.Time) *StartInput {
	id := uuid.NewString()
	attrs.OriginalExecutionRunId = id
	// The server gives the new run a request ID of its own.
	return &StartInput{Namespace: r.ns, WorkflowID: r.wfID, RunID: id, Attrs: pj(attrs), StartTime: now.UTC(), RequestID: uuid.NewString()}
}

// executionTime is when the run's first task was due: its start, and the
// wait before that task.
func (r *run) executionTime() time.Time {
	return r.in.StartTime.Add(r.attrs.GetFirstWorkflowTaskBackoff().AsDuration())
}

// minBackoff is the wait before the first task of the run that continues
// this one at now, which would be wait: longer when this run's execution
// time and that task would be closer than
// Options.WorkflowIDReuseMinimalInterval, as on a Temporal server
// (ContinueAsNewMinBackoff).
func (r *run) minBackoff(wait time.Duration, now time.Time) time.Duration {
	lifetime := now.Sub(r.executionTime())
	if interval := r.f.minimalReuseInterval(); lifetime+wait < interval {
		return interval - lifetime
	}
	return wait
}

// cronBackoff is the wait until a cron schedule's first time from
// scheduled on that is not before now, rounded up to the second, as on a
// Temporal server (GetBackoffForNextSchedule): scheduled itself while now
// is before it.
func cronBackoff(schedule string, scheduled, now time.Time) (time.Duration, error) {
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return 0, err
	}
	scheduled, now = scheduled.UTC(), now.UTC()
	next := scheduled
	if !now.Before(scheduled) {
		next = sched.Next(scheduled)
		for !next.IsZero() && next.Before(now) {
			next = sched.Next(next)
		}
	}
	if next.IsZero() {
		return 0, errors.New("no time satisfies the schedule")
	}
	d := next.Sub(now)
	return time.Duration(math.Ceil(d.Seconds())) * time.Second, nil
}
