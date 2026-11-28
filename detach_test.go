package romancy

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// detachApp has a workflow that, once an event resumes it, detaches and
// blocks in an activity until release closes or the run is cancelled, and
// one that ends once an event resumes it. One resumption at a time: a run
// that holds its slot holds back every other.
func detachApp(t *testing.T) (app *App, long, short Workflow[acceptedOrder, string], entered <-chan struct{}, release chan struct{}, cleanup func()) {
	t.Helper()
	app, cleanup = createTestApp(t, WithWorkflowResumptionInterval(20*time.Millisecond), WithMaxConcurrentResumptions(1))
	in := make(chan struct{})
	release = make(chan struct{})
	var enter sync.Once
	block := DefineActivity("detach_block", func(ctx context.Context, _ acceptedOrder) (string, error) {
		enter.Do(func() { close(in) })
		select {
		case <-release:
			return "released", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, WithTransactional[acceptedOrder, string](false))
	long = DefineWorkflow("detach.long", func(ctx *WorkflowContext, o acceptedOrder) (string, error) {
		if _, err := WaitEvent[map[string]any](ctx, "detach.go_long"); err != nil {
			return "", err
		}
		ctx.Detach()
		ctx.Detach() // a second call does nothing
		return block.Execute(ctx, o)
	})
	short = DefineWorkflow("detach.short", func(ctx *WorkflowContext, o acceptedOrder) (string, error) {
		if _, err := WaitEvent[map[string]any](ctx, "detach.go_short"); err != nil {
			return "", err
		}
		return o.OrderID, nil
	})
	RegisterWorkflow(app, long)
	RegisterWorkflow(app, short)
	require.NoError(t, app.Start(context.Background()))
	return app, long, short, in, release, cleanup
}

func requireStatusWithin(t *testing.T, app *App, id string, status storage.WorkflowStatus, within time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		inst, err := app.storage.GetInstance(context.Background(), id)
		return err == nil && inst != nil && inst.Status == status
	}, within, 10*time.Millisecond, "instance %s did not become %s", id, status)
}

// A run the resumption loop resumed that detaches holds back neither the
// loop's next round nor its one slot: another instance is resumed and ends
// while the detached run still waits.
func TestDetachedRunDoesNotHoldBackTheResumptionLoop(t *testing.T) {
	app, long, short, entered, release, cleanup := detachApp(t)
	defer cleanup()
	ctx := context.Background()
	longID, err := StartWorkflow(ctx, app, long, acceptedOrder{OrderID: "long"})
	require.NoError(t, err)
	shortID, err := StartWorkflow(ctx, app, short, acceptedOrder{OrderID: "short"})
	require.NoError(t, err)
	requireStatusWithin(t, app, longID, storage.StatusWaitingForMessage, 5*time.Second)
	requireStatusWithin(t, app, shortID, storage.StatusWaitingForMessage, 5*time.Second)

	w := postCloudEvent(app, "detach.go_long", `{}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	within(t, entered, "the detached run's activity")

	w = postCloudEvent(app, "detach.go_short", `{}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	requireStatusWithin(t, app, shortID, storage.StatusCompleted, 3*time.Second)

	close(release)
	requireStatusWithin(t, app, longID, storage.StatusCompleted, 5*time.Second)
}

// Shutdown still waits for a detached run: the cancelled run hands its
// lock back before the storage closes.
func TestShutdownWaitsForADetachedRun(t *testing.T) {
	app, long, _, entered, _, cleanup := detachApp(t)
	defer cleanup()
	ctx := context.Background()
	longID, err := StartWorkflow(ctx, app, long, acceptedOrder{OrderID: "long"})
	require.NoError(t, err)
	requireStatusWithin(t, app, longID, storage.StatusWaitingForMessage, 5*time.Second)
	w := postCloudEvent(app, "detach.go_long", `{}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	within(t, entered, "the detached run's activity")

	require.NoError(t, app.Shutdown(ctx))
	requireRunningAndUnlocked(t, app, "detach.long")
}

// The end of a detached run wakes the resumption loop. The loop polled on
// and backed off while the run went on, and a loop that waits for its batch
// polls again soon after the batch ends: an instance another process makes
// resumable right after the run suspends must not wait out the backoff.
func TestDetachedRunEndWakesTheResumptionLoop(t *testing.T) {
	app, cleanup := createTestApp(t) // not started: no loop takes the wake
	defer cleanup()
	app.ctx = context.Background()
	freed := 0
	_, slot := app.newRunSlot(func() { freed++ })
	slot.detach()
	slot.detach()
	require.Equal(t, 1, freed, "detaching gives the slot back once")
	select {
	case <-app.resumeWakeEvent:
		t.Fatal("detaching woke the resumption loop")
	default:
	}
	slot.end()
	slot.end()
	require.Equal(t, 1, freed, "the end of a detached run gave the slot back again")
	select {
	case <-app.resumeWakeEvent:
	default:
		t.Fatal("the end of a detached run did not wake the resumption loop")
	}
}
