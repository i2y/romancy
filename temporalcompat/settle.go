package temporalcompat

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/i2y/romancy/internal/storage"
)

// A Temporal server writes what a request causes before it answers: a
// history read right after StartWorkflowExecution shows the first workflow
// task's scheduled event, one after SignalWorkflowExecution the signal, one
// after RespondWorkflowTaskCompleted the next task. Here the run's driver
// writes them, after the request returned (the round in flight is in its
// memory until it is recorded). A history read therefore waits, for a
// bounded time, until the driver of this process that runs the execution
// has taken in what came before the read (awaitSettled). A run another
// process runs is read as it is.

// settleWait bounds how long a history read waits for the run's driver
// (awaitSettled).
const settleWait = 2 * time.Second

// restState is what a run's driver had taken in when it last waited
// (run.rested): the pokes, answers and activity outcomes of localRun.
type restState struct {
	// final: the run closed; its history does not change any more.
	final bool
	// buffered: a worker has the run's workflow task, and what comes waits
	// for the next one; a Temporal server buffers it out of the history.
	buffered bool
	pokes    int64
	answers  int64
	outcomes int64
}

// wants is what a history read that starts now waits for the driver to have
// taken in.
func (lr *localRun) wants() restState {
	return restState{pokes: lr.pokes.Load(), answers: lr.answers.Load(), outcomes: lr.outcomes.Load()}
}

// settled reports whether the driver waits with want taken in.
func (lr *localRun) settled(want restState) bool {
	s := lr.rest.Load()
	switch {
	case s == nil:
		return false // the driver has not waited yet: it replays, or builds the first task
	case s.final:
		return true
	case s.answers < want.answers:
		return false
	case s.buffered:
		return true
	}
	return s.pokes >= want.pokes && s.outcomes >= want.outcomes
}

// awaitSettled waits, for at most settleWait, until the history of runID
// shows what came before now (see above): while the run's driver in this
// process has not taken it in, and while a run this process runs has no
// driver yet but is about to (just started, or woken by a message).
func (f *Frontend) awaitSettled(ctx context.Context, runID string) {
	deadline := time.Now().Add(settleWait)
	var seen *localRun
	var want restState
	for {
		if lr := f.local(runID); lr != nil {
			if lr != seen {
				seen, want = lr, lr.wants()
			}
			if lr.settled(want) {
				return
			}
		} else if starting, err := f.startingHere(ctx, runID); err != nil || !starting {
			return
		}
		if !time.Now().Before(deadline) {
			f.log.Info("history read: the run's driver did not take in what came before in time", "run", runID)
			return
		}
		if sleepCtx(ctx, 2*time.Millisecond) != nil {
			return
		}
	}
}

// awaitTallied waits, for at most settleWait, until the driver of runID in
// this process has counted the inbox messages that came while a worker has
// the run's workflow task (bufferFull), or force closed the task for them:
// a Temporal server fails the task in the transaction that buffers one
// event too many, before the request that brought it returns.
func (f *Frontend) awaitTallied(ctx context.Context, runID string) {
	lr := f.local(runID)
	if lr == nil {
		return
	}
	want := lr.pokes.Load()
	deadline := time.Now().Add(settleWait)
	for {
		if s := lr.rest.Load(); !lr.tallying.Load() || s == nil || s.final || s.pokes >= want || f.local(runID) != lr {
			return
		}
		if !time.Now().Before(deadline) {
			f.log.Info("the run's driver did not count the inputs for the next task in time", "run", runID)
			return
		}
		if sleepCtx(ctx, time.Millisecond) != nil {
			return
		}
	}
}

// startingHere reports whether a run that has no driver in this process is
// about to get one: its romancy instance is running and not locked by
// another process, and this process runs its task queue.
func (f *Frontend) startingHere(ctx context.Context, runID string) (bool, error) {
	inst, err := f.app.Storage().GetInstance(ctx, runID)
	if err != nil || inst == nil || inst.Status != storage.StatusRunning {
		return false, err
	}
	if inst.LockedBy != "" && !strings.HasPrefix(inst.LockedBy, f.app.WorkerID()+"#") {
		return false, nil
	}
	return slices.ContainsFunc(f.opts.TaskQueues, func(q string) bool { return WorkflowName(q) == inst.WorkflowName }), nil
}

// rested publishes what the driver has taken in as it waits (restState).
func (r *run) rested(buffered bool) {
	if r.local != nil {
		r.local.rest.Store(&restState{
			buffered: buffered, pokes: r.pokesSeen, answers: r.local.answers.Load(), outcomes: r.outcomesSeen,
		})
	}
}

// restedFinal publishes that the run closed (restState.final).
func (r *run) restedFinal() {
	if r.local != nil {
		r.local.rest.Store(&restState{final: true})
	}
}

// answered counts an RPC the driver answers, before it answers: a history
// read that starts after the RPC returned waits for the driver to wait
// again, with what the answer recorded and what followed from it taken in.
func (r *run) answered() {
	if r.local != nil {
		r.local.answers.Add(1)
	}
}

// pokesTaken marks the pokes so far as taken in: the driver is about to
// take the inbox's messages, which every poke before now published first.
func (r *run) pokesTaken() {
	if r.local != nil {
		r.pokesSeen = r.local.pokes.Load()
	}
}
