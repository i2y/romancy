package temporalcompat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/storage"
)

// A Temporal server terminates a run in one write (TerminateWorkflow): the
// workflow task a worker has fails with FORCE_CLOSE_COMMAND, the inputs
// buffered for the next task follow (FlushBufferedEvents), and then the
// terminated event. Here the task in flight and those inputs are in the
// memory of the run's driver. A terminate therefore holds the driver of
// this process still where it waits (freezeRun, run.hold), writes the
// events it gives in its terminate record (terminateRecord.Events, which
// the history shows before the terminated event), and then tells it how
// the terminate ended: a driver whose run was terminated stops without
// recording anything more. A run another process runs, or none, is
// terminated after its recorded events.

// freezeTries is how many snapshots of a held run a terminate takes when
// an inbox message makes the last one stale; it uses the last as it is.
const freezeTries = 3

// holdLimit bounds how long a driver holds still for a terminate that does
// not end: the run then aborts, and a new run replays it.
const holdLimit = time.Minute

// errStaleFreeze: an inbox message came after the held run's snapshot. The
// terminate's transaction is rolled back, and tried again with a new one.
var errStaleFreeze = errors.New("temporalcompat: an inbox message came after the held run's snapshot")

// holdCmd is what a terminate tells the driver it holds (run.hold).
type holdCmd int

const (
	holdMore       holdCmd = iota // take what came since, and give the events again
	holdTerminated                // the terminate committed
	holdReleased                  // it did not: go on
)

// freezeReq asks a run's driver to hold still where it waits (run.hold).
// Both channels are buffered: neither side waits for the other to read.
type freezeReq struct {
	reply chan heldRound
	ctl   chan holdCmd
}

// heldRound is what a terminate writes before its event while the run's
// driver holds still: events, with IDs from the run's next on, and next,
// the terminated event's ID. seq is the last inbox message they took in.
// err: the driver stopped holding, with that error.
type heldRound struct {
	events []*historypb.HistoryEvent
	next   int64
	seq    int64
	err    error
}

// frozenRun is a run whose driver holds still for a terminate (freezeRun).
type frozenRun struct {
	runID string
	req   freezeReq
	cur   heldRound
	gone  bool // the driver stopped holding: the terminate has no events
	last  bool // the last try: terminateIn uses a stale snapshot as it is
	// terminated is set once a transaction that terminated the run with
	// the snapshot committed (terminateIn).
	terminated atomic.Bool
}

type frozenKey struct{}

// frozenIn is the held run of a terminate's transaction, if it holds runID.
func frozenIn(ctx context.Context, runID string) *frozenRun {
	fz, _ := ctx.Value(frozenKey{}).(*frozenRun)
	if fz == nil || fz.gone || fz.runID != runID {
		return nil
	}
	return fz
}

// withFrozen runs fn, a transaction that may terminate the run runID
// (terminateIn), with the run's driver held still (freezeRun), and tells
// the driver how it ended. A snapshot that an inbox message made stale is
// taken again (errStaleFreeze), freezeTries times at most.
func (f *Frontend) withFrozen(ctx context.Context, runID string, fn func(ctx context.Context) error) error {
	fz := f.freezeRun(ctx, runID)
	if fz == nil {
		return fn(ctx)
	}
	defer fz.end()
	ctx = context.WithValue(ctx, frozenKey{}, fz)
	for try := 1; ; try++ {
		fz.last = try >= freezeTries
		err := fn(ctx)
		if !errors.Is(err, errStaleFreeze) {
			return err
		}
		fz.refresh()
	}
}

// freezeRun holds the driver of runID still, when this process runs the
// run, once it took in what the requests before this one wrote
// (awaitSettled). nil when there is no driver here, or it does not come to
// wait in time.
func (f *Frontend) freezeRun(ctx context.Context, runID string) *frozenRun {
	if runID == "" {
		return nil
	}
	f.awaitSettled(ctx, runID)
	lr := f.local(runID)
	if lr == nil {
		return nil
	}
	fr := freezeReq{reply: make(chan heldRound, 1), ctl: make(chan holdCmd, 1)}
	t := time.NewTimer(settleWait)
	defer t.Stop()
	select {
	case lr.freeze <- fr:
	case <-lr.gone:
		return nil
	case <-t.C:
		f.log.Info("terminate: the run's driver did not come to wait in time", "run", runID)
		return nil
	case <-ctx.Done():
		return nil
	}
	fz := &frozenRun{runID: runID, req: fr, cur: <-fr.reply} // the driver always replies
	if fz.cur.err != nil {
		return nil // it stopped holding
	}
	return fz
}

// refresh asks the held driver for a new snapshot, with what came since.
func (fz *frozenRun) refresh() {
	if fz.gone {
		return
	}
	fz.req.ctl <- holdMore
	if fz.cur = <-fz.req.reply; fz.cur.err != nil {
		fz.gone = true
	}
}

// end tells the held driver how the terminate ended.
func (fz *frozenRun) end() {
	if fz.gone {
		return
	}
	if fz.terminated.Load() {
		fz.req.ctl <- holdTerminated
		return
	}
	fz.req.ctl <- holdReleased
}

// stale reports whether an inbox message came after the snapshot, in tx:
// the terminate takes the run's record lock first, which a sender takes
// too (openRun).
func (fz *frozenRun) stale(tx context.Context, st storage.Storage) (bool, error) {
	msgs, err := st.ChannelMessagesAfter(tx, inboxChannel(fz.runID), fz.cur.seq)
	return len(msgs) > 0, err
}

// heldEvents is the round a terminate of the held run writes, for
// terminateIn: its events and the terminated event's ID, or nothing when
// the snapshot is stale and tx is not the last try.
func (fz *frozenRun) heldEvents(tx context.Context, st storage.Storage) (*heldRound, error) {
	stale, err := fz.stale(tx, st)
	if err != nil {
		return nil, err
	}
	if stale && !fz.last {
		return nil, errStaleFreeze
	}
	afterCommit(tx, st, func(context.Context) { fz.terminated.Store(true) })
	return &fz.cur, nil
}

// holdFirstError fails a transaction that would terminate runID, which a
// driver of this process runs, without holding it still (askHold): the
// caller tries again with the run held (withFrozen).
type holdFirstError struct{ runID string }

func (e *holdFirstError) Error() string {
	return fmt.Sprintf("temporalcompat: the terminate of run %s holds it still first", e.runID)
}

// holdAskedKey marks a transaction tried again after a holdFirstError: it
// does not ask again, held or not.
type holdAskedKey struct{}

// askHold is the holdFirstError of a terminate of runID in tx, a
// transaction that may be tried again with the run held: nil when the run
// is held, a hold was asked already, or no driver here runs it.
func (f *Frontend) askHold(tx context.Context, runID string) error {
	if frozenIn(tx, runID) != nil || tx.Value(holdAskedKey{}) != nil || f.local(runID) == nil {
		return nil
	}
	return &holdFirstError{runID: runID}
}

// openRunID is the ID of the open run exec names, read outside a
// transaction, for a terminate that holds the run still (withFrozen):
// empty when there is none.
func (f *Frontend) openRunID(ctx context.Context, exec *commonpb.WorkflowExecution) string {
	rec, err := readRecord[wfRecord](ctx, f.app.Storage(), wfPath(f.opts.Namespace, exec.GetWorkflowId()))
	if err != nil || rec == nil || !rec.Open {
		return ""
	}
	if run := exec.GetRunId(); run != "" && run != rec.RunID {
		return ""
	}
	return rec.RunID
}

// hold holds the driver still for a terminate (freezeReq): it takes the
// inputs there are now (inputsNow) and gives the terminate the events of
// a close now, which round makes of them, until the terminate ends. It
// returns errTerminated once the terminate committed. When it did not, the
// inputs taken wait for the driver's next look (run.held).
func (r *run) hold(fr freezeReq, round func(inputs []*historypb.HistoryEvent) []*historypb.HistoryEvent) error {
	r.log.Info("a terminate holds the run still")
	limit := time.NewTimer(holdLimit)
	defer limit.Stop()
	var inputs []*historypb.HistoryEvent
	for {
		in, err := r.inputsNow()
		inputs = append(inputs, in...)
		if err != nil {
			r.held = inputs
			fr.reply <- heldRound{err: err}
			return err
		}
		evs := round(inputs)
		next := r.nextID
		if len(evs) > 0 {
			next = evs[len(evs)-1].EventId + 1
		}
		fr.reply <- heldRound{events: evs, next: next, seq: r.inboxSeq}
		select {
		case cmd := <-fr.ctl:
			switch cmd {
			case holdMore:
				continue
			case holdTerminated:
				return errTerminated
			}
			r.log.Info("the terminate that held the run did not happen: the run goes on", "inputs", len(inputs))
			r.held = inputs
			return nil
		case <-limit.C:
			return fmt.Errorf("a terminate held the run for %s: %w", holdLimit, romancy.ErrRunAborted)
		case <-r.ctx.Done():
			return fmt.Errorf("run context: %v: %w", r.ctx.Err(), romancy.ErrRunAborted)
		}
	}
}

// withInputs is a close's round with a workflow task in flight: the
// task's events (numbered), then the inputs.
func (r *run) withInputs(task, inputs []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	next := r.nextID
	if len(task) > 0 {
		next = task[len(task)-1].EventId + 1
	}
	return append(slices.Clone(task), r.numbered(inputs, next)...)
}

// idleRound is a terminate's round while the run waits with no workflow
// task in flight: the inputs it carries, which a Temporal server wrote as
// they came, and the task the first of them that needs one scheduled,
// unless the run waits for its first task's backoff.
func (r *run) idleRound(inputs []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	evs := r.numbered(append(slices.Clone(r.carry), inputs...), r.nextID)
	if len(evs) == 0 || r.inBackoff || (!r.needsTask(r.carry) && !r.needsTask(inputs)) {
		return evs
	}
	tq, _ := r.nextTaskQueue()
	sched := newEvent(time.Now(), &historypb.WorkflowTaskScheduledEventAttributes{
		TaskQueue: tq, StartToCloseTimeout: durationpb.New(r.wtTimeout()), Attempt: 1,
	})
	sched.EventId = evs[len(evs)-1].EventId + 1
	return append(evs, sched)
}
