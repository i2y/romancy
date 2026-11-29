package temporalcompat

import (
	"context"
	"slices"
	"time"

	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
)

// eagerWaitMax bounds how long a start waits for its run's driver to take
// the first workflow task for it, when its context has no earlier deadline.
const eagerWaitMax = 10 * time.Second

// eagerClaim is a start's claim on its new run's first workflow task (eager
// workflow start). A Temporal server writes the task's scheduled and
// started events in the start's transaction and returns the task in the
// response; here the run's driver takes the task for the starter at its
// first dispatch, instead of queueing it, and gives the starter the task.
// The start registers the claim before its transaction commits, so that a
// driver of this process always finds it; a driver of another process, or
// one that comes after the start stopped waiting, queues the task as usual.
type eagerClaim struct {
	runID     string
	identity  string // the start's identity, which the started event names
	requestID string // the start's request ID, which the started event carries
	// done is closed once the driver took the task (resp) or failed to.
	done chan struct{}
	resp *workflowservice.PollWorkflowTaskQueueResponse
}

// eagerStart reports whether a start gets its run's first workflow task in
// the response, as a Temporal server's Starter.prepare decides: when it asks
// for it, the namespace allows it (Options.EnableEagerWorkflowStart), and
// the first task has no backoff (no start delay or cron schedule). The run
// must also be one this process drives (Options.TaskQueues): another
// process's driver queues the task.
func (f *Frontend) eagerStart(req *workflowservice.StartWorkflowExecutionRequest) bool {
	return req.GetRequestEagerExecution() && f.opts.EnableEagerWorkflowStart &&
		req.GetCronSchedule() == "" && req.GetWorkflowStartDelay().AsDuration() <= 0 &&
		slices.Contains(f.opts.TaskQueues, req.GetTaskQueue().GetName())
}

// claimEager registers a start's claim on the first task of its new run.
func (f *Frontend) claimEager(runID string, req *workflowservice.StartWorkflowExecutionRequest) *eagerClaim {
	c := &eagerClaim{runID: runID, identity: req.GetIdentity(), requestID: req.GetRequestId(), done: make(chan struct{})}
	f.mu.Lock()
	f.eager[runID] = c
	f.mu.Unlock()
	return c
}

// dropEager removes a claim no driver took: its run's first task is queued.
// It reports whether the claim was still there.
func (f *Frontend) dropEager(c *eagerClaim) bool {
	if c == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.eager[c.runID] != c {
		return false
	}
	delete(f.eager, c.runID)
	return true
}

// takeEager is the claim on a run's first task, which the run's driver takes
// for the starter: nil when there is none.
func (f *Frontend) takeEager(runID string) *eagerClaim {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.eager[runID]
	delete(f.eager, runID)
	return c
}

// gaveEager tells the starter of claim c that the driver took the task it
// (it), or failed to (nil).
func (f *Frontend) gaveEager(c *eagerClaim, it *wtItem) {
	if it != nil {
		f.mu.Lock()
		c.resp = proto.Clone(it.resp).(*workflowservice.PollWorkflowTaskQueueResponse)
		f.mu.Unlock()
	}
	close(c.done)
}

// awaitEager waits for the driver to take the first task of the start's run
// for it, and returns the task: nil when the driver did not take it in time
// (it queues the task then) or could not.
func (f *Frontend) awaitEager(ctx context.Context, c *eagerClaim) *workflowservice.PollWorkflowTaskQueueResponse {
	wait := eagerWaitMax
	if d, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(d)-time.Second)
	}
	t := time.NewTimer(max(wait, 0))
	defer t.Stop()
	select {
	case <-c.done:
	case <-ctx.Done():
	case <-t.C:
	}
	if f.dropEager(c) {
		return nil
	}
	// The driver has the claim: it is taking the task now.
	select {
	case <-c.done:
	case <-ctx.Done():
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return c.resp
}

// firstTaskAgain is the first workflow task of run runID for a start whose
// request ID the run took, as a Temporal server's respondToRetriedRequest
// returns it to a retried eager start: while the task is started, before
// it timed out or failed (its started event is event 3 and it is attempt 1),
// and nil otherwise. A claim the driver has not taken yet is waited for.
func (f *Frontend) firstTaskAgain(ctx context.Context, runID string) *workflowservice.PollWorkflowTaskQueueResponse {
	f.mu.Lock()
	c := f.eager[runID]
	f.mu.Unlock()
	if c != nil {
		t := time.NewTimer(eagerWaitMax)
		defer t.Stop()
		select {
		case <-c.done:
		case <-ctx.Done():
			return nil
		case <-t.C:
			return nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.inflight[runID]
	if it == nil || it.polledFrom == "" || it.started.GetEventId() != 3 || it.resp.GetAttempt() > 1 {
		return nil
	}
	return proto.Clone(it.resp).(*workflowservice.PollWorkflowTaskQueueResponse)
}
