package temporalcompat

import (
	"encoding/json"
	"fmt"

	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy"
)

// While a worker has a run's workflow task, a Temporal server buffers what
// comes for the next task out of the history, and the transaction that
// buffers more than it allows (BufferSizeAcceptable: more than
// MaximumBufferedEventsBatch events, or more than
// MaximumBufferedEventsSizeInBytes of them) fails the task with
// FORCE_CLOSE_COMMAND, writes what waited and schedules the next task
// (closeTransactionHandleBufferedEventsLimit). Here inbox messages wait in
// the inbox, and the run's driver counts them on each inbox poke and at
// each tick (dispatch, bufferFull); activity outcomes and due timers it
// takes as they come (run.held). A request whose inbox message the driver
// counts waits until it has (awaitTallied): the task has failed by the time
// the request that was one too many returns, as on a Temporal server, when
// this process runs the run.

// bufferTally is what bufferFull counted of the inbox messages after the
// one at after.
type bufferTally struct {
	after   int64
	events  int
	bytes   int
	cancel  bool           // a cancel request was counted: a second one has no event
	closing map[int64]bool // children whose close was counted, by initiated event ID
}

// bufferFull reports whether more waits for the next workflow task than a
// Temporal server buffers. It takes the activity outcomes and due timers
// there are into r.held, and counts them and the inbox messages that came
// since it last looked.
func (r *run) bufferFull(t *bufferTally) (bool, error) {
	var pokes int64
	if r.local != nil {
		pokes = r.local.pokes.Load() // each poke published its message first
	}
	for more := true; more; {
		select {
		case d := <-r.done:
			in, err := r.onDone(d)
			if err != nil {
				return false, err
			}
			r.held = append(r.held, in...)
		default:
			more = false
		}
	}
	r.held = append(r.held, r.dueTimers()...)
	msgs, err := r.s.ChannelMessagesAfter(r.ctx.Context(), inboxChannel(r.runID), t.after)
	if err != nil {
		return false, fmt.Errorf("peek inbox: %v: %w", err, romancy.ErrRunAborted)
	}
	for _, m := range msgs {
		t.after = max(t.after, m.ID)
		var in InboxMessage
		if json.Unmarshal(m.Data, &in) != nil {
			continue
		}
		for _, e := range r.bufferedEvents(in, t) {
			t.events++
			t.bytes += proto.Size(e)
		}
	}
	events, bytes := t.events+len(r.held), t.bytes
	for _, e := range r.held {
		bytes += proto.Size(e)
	}
	maxEvents, maxBytes := r.f.opts.MaximumBufferedEventsBatch, r.f.opts.MaximumBufferedEventsSizeInBytes
	if (maxEvents >= 0 && events > maxEvents) || (maxBytes >= 0 && bytes > maxBytes) {
		return true, nil // the force close takes the pokes in with the inputs (inputsNow)
	}
	r.pokesSeen = max(r.pokesSeen, pokes)
	return false, nil
}

// bufferedEvents is the events the inbox message m becomes when the run
// takes it (take, inboxEvent), without taking it.
func (r *run) bufferedEvents(m InboxMessage, t *bufferTally) []*historypb.HistoryEvent {
	switch m.Kind {
	case "terminated", "update":
		return nil
	case "cancel":
		if r.cancelRequested || t.cancel {
			return nil
		}
		t.cancel = true
		return []*historypb.HistoryEvent{cancelRequestedEvent(m)}
	case "child":
		ev := r.childClosedEvent(m)
		if ev == nil || t.closing[m.Initiated] {
			return nil
		}
		if t.closing == nil {
			t.closing = map[int64]bool{}
		}
		t.closing[m.Initiated] = true
		return []*historypb.HistoryEvent{ev}
	case "options":
		return []*historypb.HistoryEvent{optionsUpdatedEvent(m)}
	}
	return []*historypb.HistoryEvent{signalEvent(m)}
}

// forceCloseBuffered fails the workflow task a worker has because more
// waits for the next one than a Temporal server buffers (failWorkflowTask
// with FORCE_CLOSE_COMMAND, then ScheduleWorkflowTask): the task's failure,
// then what waited, and the worker's response finds nothing. As for any
// failure, the next task is attempt 1 on the normal queue if the run was
// sticky, else the next attempt, which is transient: what waited is
// written before it is scheduled. A transient task's failure has no event.
func (r *run) forceCloseBuffered(b *wtBuild, retryLater func()) error {
	if r.local != nil {
		defer r.local.tallying.Store(false) // the requests waiting for the count return (awaitTallied)
	}
	r.log.Warn("more waits for the next workflow task than a Temporal server buffers: the task fails with FORCE_CLOSE_COMMAND",
		"attempt", r.wtAttempt)
	r.f.forgetSticky(r.runID)
	evs, err := r.forceClosed(b, true, false)
	if err != nil {
		return err
	}
	if r.wtAttempt == 1 {
		_, err = r.record(evs, "", nil, nil, nil)
		return err
	}
	if len(evs) == 0 {
		retryLater()
		return nil
	}
	r.roundAttempt = r.wtAttempt + 1
	if _, err := r.record(evs, "", nil, nil, nil); err != nil {
		return err
	}
	r.closeAttempted = false
	r.shareTaskState()
	return nil
}
