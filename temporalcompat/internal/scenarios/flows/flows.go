// Package flows holds the Temporal workflows and activities of the spike's
// scenarios. They are ordinary Temporal Go SDK code, registered on an
// ordinary worker.Worker.
package flows

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Register registers the workflows of one code version on a worker: v1, v2
// (adds GetVersion before the charge) or v2nover (changes the charge
// without it).
func Register(w worker.Registry, code string) error {
	wf := func(fn any, name string) { w.RegisterWorkflowWithOptions(fn, workflow.RegisterOptions{Name: name}) }
	wf(SelectorWorkflow, "SelectorWorkflow")
	wf(CancellableWorkflow, "CancellableWorkflow")
	wf(SignalDrainWorkflow, "SignalDrainWorkflow")
	switch code {
	case "v1":
		wf(OrderV1, "OrderWorkflow")
		wf(QuickOrderV1, "QuickOrderWorkflow")
	case "v2":
		wf(OrderV2, "OrderWorkflow")
		wf(QuickOrderV1, "QuickOrderWorkflow")
	case "v2nover":
		wf(OrderV2NoVersion, "OrderWorkflow")
		wf(QuickOrderV2NoVersion, "QuickOrderWorkflow")
	default:
		return fmt.Errorf("unknown code version %q", code)
	}
	for name, fn := range map[string]any{
		"Slow": Slow, "Reserve": Reserve, "ChargeV1": ChargeV1, "ChargeV2": ChargeV2, "Ship": Ship,
		"LongWork": LongWork, "LongWorkHeartbeat": LongWorkHeartbeat, "Cleanup": Cleanup, "AfterWork": AfterWork,
	} {
		w.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
	}
	return nil
}

// activityOptions has a short StartToClose timeout: an attempt lost with its
// worker times out when it runs out (on a Temporal server and on romancy),
// and the scenarios that kill workers should not wait long for that.
var activityOptions = workflow.ActivityOptions{StartToCloseTimeout: 12 * time.Second}

// --- scenario 1: Selector over an activity, timers and a signal ---------

type SelectorInput struct {
	ActivitySeconds int
	TimerSeconds    int
	Timer2Seconds   int
}

// SelectorWorkflow first waits on an activity, a timer and a signal at once
// (the activity keeps the run in the process), then on a timer and a signal
// with nothing running (the run suspends on the inbox). Signals reach the
// selector through a coroutine and a workflow.Channel.
func SelectorWorkflow(ctx workflow.Context, in SelectorInput) ([]string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	var events []string
	start := workflow.Now(ctx)
	at := func() string { return fmt.Sprintf("@%.0fs", workflow.Now(ctx).Sub(start).Seconds()) }

	signals := workflow.NewChannel(ctx)
	workflow.Go(ctx, func(ctx workflow.Context) {
		ch := workflow.GetSignalChannel(ctx, "poke")
		for {
			var v string
			ch.Receive(ctx, &v)
			signals.Send(ctx, v)
		}
	})

	act := workflow.ExecuteActivity(ctx, "Slow", in.ActivitySeconds)
	timer := workflow.NewTimer(ctx, time.Duration(in.TimerSeconds)*time.Second)
	sel := workflow.NewSelector(ctx)
	sel.AddFuture(act, func(f workflow.Future) {
		var s string
		if err := f.Get(ctx, &s); err != nil {
			s = "error:" + err.Error()
		}
		events = append(events, "activity:"+s+at())
	})
	sel.AddFuture(timer, func(workflow.Future) { events = append(events, "timer"+at()) })
	sel.AddReceive(signals, func(c workflow.ReceiveChannel, _ bool) {
		var s string
		c.Receive(ctx, &s)
		events = append(events, "signal:"+s+at())
	})
	for range 3 {
		sel.Select(ctx)
	}

	timer2 := workflow.NewTimer(ctx, time.Duration(in.Timer2Seconds)*time.Second)
	sel2 := workflow.NewSelector(ctx)
	sel2.AddFuture(timer2, func(workflow.Future) { events = append(events, "timer2"+at()) })
	sel2.AddReceive(signals, func(c workflow.ReceiveChannel, _ bool) {
		var s string
		c.Receive(ctx, &s)
		events = append(events, "signal:"+s+at())
	})
	for range 2 {
		sel2.Select(ctx)
	}
	return events, nil
}

func Slow(ctx context.Context, seconds int) (string, error) {
	logEvent(ctx, "start")
	if err := sleep(ctx, time.Duration(seconds)*time.Second); err != nil {
		logEvent(ctx, "cancelled")
		return "", err
	}
	logEvent(ctx, "end")
	return "slow-done", nil
}

// --- scenarios 2 and 3: an order, and the code changing under it ---------

// OrderWorkflow reserves, charges and ships. The charge changes between
// code versions.
func OrderV1(ctx workflow.Context, order string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	reserved, err := run(ctx, "Reserve", order)
	if err != nil {
		return "", err
	}
	charged, err := run(ctx, "ChargeV1", order)
	if err != nil {
		return "", err
	}
	shipped, err := run(ctx, "Ship", order)
	if err != nil {
		return "", err
	}
	return reserved + " " + charged + " " + shipped, nil
}

func OrderV2(ctx workflow.Context, order string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	reserved, err := run(ctx, "Reserve", order)
	if err != nil {
		return "", err
	}
	v := workflow.GetVersion(ctx, "charge-v2", workflow.DefaultVersion, 1)
	charge := "ChargeV1"
	if v == 1 {
		charge = "ChargeV2"
	}
	charged, err := run(ctx, charge, order)
	if err != nil {
		return "", err
	}
	shipped, err := run(ctx, "Ship", order)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %s %s (version %d)", reserved, charged, shipped, v), nil
}

func OrderV2NoVersion(ctx workflow.Context, order string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	reserved, err := run(ctx, "Reserve", order)
	if err != nil {
		return "", err
	}
	charged, err := run(ctx, "ChargeV2", order)
	if err != nil {
		return "", err
	}
	shipped, err := run(ctx, "Ship", order)
	if err != nil {
		return "", err
	}
	return reserved + " " + charged + " " + shipped, nil
}

// QuickOrderWorkflow reserves and charges: the task that receives the
// charge's result completes the workflow.
func QuickOrderV1(ctx workflow.Context, order string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	reserved, err := run(ctx, "Reserve", order)
	if err != nil {
		return "", err
	}
	charged, err := run(ctx, "ChargeV1", order)
	if err != nil {
		return "", err
	}
	return reserved + " " + charged, nil
}

func QuickOrderV2NoVersion(ctx workflow.Context, order string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	reserved, err := run(ctx, "Reserve", order)
	if err != nil {
		return "", err
	}
	charged, err := run(ctx, "ChargeV2", order)
	if err != nil {
		return "", err
	}
	return reserved + " " + charged, nil
}

func run(ctx workflow.Context, name, order string) (string, error) {
	var out string
	err := workflow.ExecuteActivity(ctx, name, order).Get(ctx, &out)
	return out, err
}

func Reserve(ctx context.Context, order string) (string, error) { return step(ctx, "reserved:"+order) }
func ChargeV1(ctx context.Context, _ string) (string, error)    { return step(ctx, "charged-v1") }
func ChargeV2(ctx context.Context, _ string) (string, error)    { return step(ctx, "charged-v2") }
func Ship(ctx context.Context, _ string) (string, error)        { return step(ctx, "shipped") }

func step(ctx context.Context, result string) (string, error) {
	logEvent(ctx, "start")
	if err := sleep(ctx, stepDuration()); err != nil {
		logEvent(ctx, "cancelled")
		return "", err
	}
	logEvent(ctx, "end")
	return result, nil
}

// --- scenario 4: cancel and terminate during an activity -----------------

type CancelInput struct {
	WorkSeconds int
	// Heartbeat runs LongWorkHeartbeat (heartbeat timeout 2s) and waits for
	// its cancellation; otherwise LongWork, which does not heartbeat, with
	// the default TRY_CANCEL.
	Heartbeat bool
}

// CancellableWorkflow runs LongWork; when cancelled it cleans up in a
// disconnected context and reports the cancellation.
func CancellableWorkflow(ctx workflow.Context, in CancelInput) (string, error) {
	opts, name := activityOptions, "LongWork"
	opts.StartToCloseTimeout = time.Minute
	if in.Heartbeat {
		opts.HeartbeatTimeout = 2 * time.Second
		opts.WaitForCancellation = true
		name = "LongWorkHeartbeat"
	}
	actx := workflow.WithActivityOptions(ctx, opts)
	err := workflow.ExecuteActivity(actx, name, in.WorkSeconds).Get(actx, nil)
	if temporal.IsCanceledError(err) {
		dctx, _ := workflow.NewDisconnectedContext(ctx)
		dctx = workflow.WithActivityOptions(dctx, activityOptions)
		var note string
		_ = workflow.ExecuteActivity(dctx, "Cleanup", "after cancel").Get(dctx, &note)
		return "", err
	}
	if err != nil {
		return "", err
	}
	ctx = workflow.WithActivityOptions(ctx, activityOptions)
	var after string
	if err := workflow.ExecuteActivity(ctx, "AfterWork").Get(ctx, &after); err != nil {
		return "", err
	}
	return "work done, " + after, nil
}

func LongWork(ctx context.Context, seconds int) error {
	logEvent(ctx, "start")
	if err := sleep(ctx, time.Duration(seconds)*time.Second); err != nil {
		logEvent(ctx, "cancelled ("+err.Error()+")")
		return err
	}
	logEvent(ctx, "end")
	return nil
}

// LongWorkHeartbeat heartbeats every 200ms (the SDK sends at most one per
// 0.8 × heartbeat timeout); a cancel request reaches it in the response.
func LongWorkHeartbeat(ctx context.Context, seconds int) error {
	logEvent(ctx, "start")
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		activity.RecordHeartbeat(ctx, i)
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			logEvent(ctx, "cancelled ("+err.Error()+")")
			return err
		}
	}
	logEvent(ctx, "end")
	return nil
}

func Cleanup(ctx context.Context, note string) (string, error) {
	logEvent(ctx, "ran: "+note)
	return "cleaned up", nil
}

func AfterWork(ctx context.Context) (string, error) {
	logEvent(ctx, "ran")
	return "after-work ran", nil
}

// --- scenario 5: a signal that arrives while the closing task runs -------

// SignalDrainWorkflow waits for one signal, holds its workflow task for a
// while (a slow task, under the SDK's 1s deadlock detector), drains the
// signals already delivered and returns them.
func SignalDrainWorkflow(ctx workflow.Context, holdMillis int) ([]string, error) {
	ch := workflow.GetSignalChannel(ctx, "poke")
	var got []string
	var v string
	ch.Receive(ctx, &v)
	got = append(got, v)
	if !workflow.IsReplaying(ctx) {
		logWorkflow(ctx, "got "+v)
		time.Sleep(time.Duration(holdMillis) * time.Millisecond)
	}
	for ch.ReceiveAsync(&v) {
		got = append(got, v)
	}
	return got, nil
}

// --- helpers --------------------------------------------------------------

// ActivityLogEnv names the file activities append their events to.
const ActivityLogEnv = "SPIKE_ACTIVITY_LOG"

var logMu sync.Mutex

func logEvent(ctx context.Context, what string) {
	info := activity.GetInfo(ctx)
	writeLog(fmt.Sprintf("%s wf=%s act=%s(%s) attempt=%d pid=%d %s\n",
		time.Now().Format("15:04:05.000"), info.WorkflowExecution.ID, info.ActivityType.Name,
		info.ActivityID, info.Attempt, os.Getpid(), what))
}

func logWorkflow(ctx workflow.Context, what string) {
	info := workflow.GetInfo(ctx)
	writeLog(fmt.Sprintf("%s wf=%s act=workflow(%s) attempt=%d pid=%d %s\n",
		time.Now().Format("15:04:05.000"), info.WorkflowExecution.ID, info.WorkflowType.Name, info.Attempt, os.Getpid(), what))
}

func writeLog(line string) {
	logMu.Lock()
	defer logMu.Unlock()
	if f, err := os.OpenFile(os.Getenv(ActivityLogEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(line)
		_ = f.Close()
	}
}

func stepDuration() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("SPIKE_STEP")); err == nil {
		return d
	}
	return 2 * time.Second
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
