package temporalcompat

import (
	"context"
	"testing"
)

// TestNeedsSettlingBoundsWhatIsNotTakenIn: a history limit check waits for
// the run's driver unless what the driver has not taken in cannot take the
// run past a limit: each input adds at most maxInputBytes and inputEvents
// events, and the change the scheduled event of a task and at most three
// events of its own. A response the driver has not taken in is not
// bounded.
func TestNeedsSettlingBoundsWhatIsNotTakenIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	newRun := func(sizeLimit, countLimit int64) (*Frontend, *localRun) {
		f := &Frontend{runs: map[string]*localRun{}, inflight: map[string]*wtItem{},
			opts: Options{HistorySizeLimitError: sizeLimit, HistoryCountLimitError: countLimit}}
		lr := &localRun{}
		lr.histBytes.Store(maxInputBytes)
		lr.histCount.Store(10)
		f.runs["r"] = lr
		return f, lr
	}
	check := func(what string, f *Frontend, want bool) {
		t.Helper()
		if got := f.needsSettling(ctx, "r"); got != want {
			t.Fatalf("%s: needsSettling = %v, want %v", what, got, want)
		}
	}

	f, lr := newRun(3*maxInputBytes, 1000)
	check("a driver that has not waited yet", f, true)
	lr.rest.Store(&restState{})
	check("a driver that took in everything", f, false)
	lr.pokes.Store(2)
	check("two inputs, which take the run to the size limit at most", f, false)
	lr.outcomes.Store(1)
	check("three inputs, which could take the run past the size limit", f, true)
	lr.rest.Store(&restState{pokes: 2, outcomes: 1, answers: 0})
	lr.answers.Store(1)
	check("a response not taken in", f, true)

	f, lr = newRun(1<<62, 17)
	lr.rest.Store(&restState{})
	lr.pokes.Store(1)
	check("one input, which keeps the count at 16 at most", f, false)
	lr.pokes.Store(2)
	check("two inputs, which could take the count to 18", f, true)
}
