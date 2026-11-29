package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/temporalcompat"
)

// TestSignalNeverLostAtClose races a second signal against the close of a
// workflow that returns after its first: the second signal is either in
// the history (the closing task failed with UNHANDLED_COMMAND and a new
// task delivered it) or refused with NotFound. It is never accepted and
// then lost.
func TestSignalNeverLostAtClose(t *testing.T) {
	t.Parallel()
	const wfName = "close-race-workflow"
	wf := func(ctx workflow.Context) (int, error) {
		var v int
		workflow.GetSignalChannel(ctx, "s").Receive(ctx, &v)
		return v, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	unhandled := 0
	for i := range 25 {
		id := fmt.Sprintf("close-race-%d", i)
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, wfName)
		var errs [2]error
		var wg sync.WaitGroup
		for j := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if j == 1 {
					time.Sleep(time.Duration(rand.IntN(40)) * time.Millisecond)
				}
				ctx, cancel := rpcCtx(5 * time.Second)
				defer cancel()
				errs[j] = e.client.SignalWorkflow(ctx, id, "", "s", j)
			}()
		}
		wg.Wait()
		if err := getWorkflowResult(t, run, nil); err != nil {
			t.Fatalf("%s: result: %v", id, err)
		}
		inHistory := map[string]bool{}
		for _, ev := range collectHistory(t, e.client, id, run.GetRunID()) {
			if a := ev.GetWorkflowExecutionSignaledEventAttributes(); a != nil {
				inHistory[string(a.GetInput().GetPayloads()[0].GetData())] = true
			}
			if a := ev.GetWorkflowTaskFailedEventAttributes(); a != nil && a.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
				unhandled++
			}
		}
		for j, err := range errs {
			var nf *serviceerror.NotFound
			switch {
			case err == nil && !inHistory[fmt.Sprint(j)]:
				t.Fatalf("%s: signal %d was accepted but is not in the history", id, j)
			case err != nil && !errors.As(err, &nf):
				t.Fatalf("%s: signal %d: %v, want nil or NotFound", id, j, err)
			}
		}
	}
	t.Logf("closing tasks that failed with UNHANDLED_COMMAND: %d of 25", unhandled)
}

// TestSignalWakesInOrder: a run that waits gets two signals in the order
// they were accepted when the wake of the second comes before the wake of
// the first. The wake delivers the oldest message of the run's inbox, not
// the one it came for, so the run's cursor never passes the first signal.
func TestSignalWakesInOrder(t *testing.T) {
	t.Parallel()
	const wfName = "wake-order-workflow"
	wf := func(ctx workflow.Context) ([]int, error) {
		got := make([]int, 0, 2)
		ch := workflow.GetSignalChannel(ctx, "s")
		for range 2 {
			var v int
			ch.Receive(ctx, &v)
			got = append(got, v)
		}
		return got, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })
	const id = "wake-order"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, wfName)
	deadline := time.Now().Add(10 * time.Second)
	for {
		inst, err := e.app.Storage().GetInstance(context.Background(), run.GetRunID())
		if err != nil {
			t.Fatal(err)
		}
		if inst.Status == storage.StatusWaitingForMessage {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run is %s, want it waiting for a message", inst.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The first signal's wake waits until the second signal, woken first,
	// was accepted.
	first, release := make(chan struct{}), make(chan struct{})
	var wakes atomic.Int32
	temporalcompat.SetBeforeWake(e.frontend, func(string) {
		if wakes.Add(1) == 1 {
			close(first)
			<-release
		}
	})
	sent := make(chan error, 1)
	go func() {
		ctx, cancel := rpcCtx(10 * time.Second)
		defer cancel()
		sent <- e.client.SignalWorkflow(ctx, id, "", "s", 0)
	}()
	select {
	case <-first:
	case <-time.After(10 * time.Second):
		t.Fatal("the first signal never woke the run")
	}
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	err := e.client.SignalWorkflow(ctx, id, "", "s", 1)
	close(release)
	if err != nil {
		t.Fatalf("signal 1: %v", err)
	}
	if err := <-sent; err != nil {
		t.Fatalf("signal 0: %v", err)
	}
	var got []int
	if err := getWorkflowResult(t, run, &got); err != nil {
		t.Fatalf("result: %v", err)
	}
	if !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("the workflow got the signals %v, want [0 1]", got)
	}
}

// TestSignalAtCloseUnhandled sends a signal at the last moment: after the
// frontend checked the inbox for the closing task, before it records the
// round. The check under the workflow ID's lock finds it: the task fails
// with UNHANDLED_COMMAND, the signal is in the history, and a new task
// closes the workflow.
func TestSignalAtCloseUnhandled(t *testing.T) {
	t.Parallel()
	const wfName = "close-hook-workflow"
	wf := func(ctx workflow.Context) (int, error) {
		var v int
		workflow.GetSignalChannel(ctx, "s").Receive(ctx, &v)
		return v, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })
	var once sync.Once
	var lateErr error
	temporalcompat.SetBeforeCloseRound(e.frontend, func(wfID string) {
		once.Do(func() {
			ctx, cancel := rpcCtx(5 * time.Second)
			defer cancel()
			lateErr = e.client.SignalWorkflow(ctx, wfID, "", "s", 7)
		})
	})
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "close-hook"}, wfName)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, "close-hook", "", "s", 1); err != nil {
		t.Fatal(err)
	}
	var out int
	if err := getWorkflowResult(t, run, &out); err != nil || out != 1 {
		t.Fatalf("result %d, %v", out, err)
	}
	if lateErr != nil {
		t.Fatalf("the late signal was refused: %v", lateErr)
	}
	var signals, unhandled int
	for _, ev := range collectHistory(t, e.client, "close-hook", run.GetRunID()) {
		if ev.GetWorkflowExecutionSignaledEventAttributes() != nil {
			signals++
		}
		if a := ev.GetWorkflowTaskFailedEventAttributes(); a != nil && a.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_UNHANDLED_COMMAND {
			unhandled++
		}
	}
	if signals != 2 || unhandled != 1 {
		t.Fatalf("history has %d signals and %d UNHANDLED_COMMAND failures, want 2 and 1", signals, unhandled)
	}
}

// TestStartRequestIDDedup sends one start request twice: the second gets
// the run the first created. Another request for the same ID is refused.
func TestStartRequestIDDedup(t *testing.T) {
	t.Parallel()
	const wfName = "dedup-workflow"
	wf := func(ctx workflow.Context) error {
		workflow.GetSignalChannel(ctx, "done").Receive(ctx, nil)
		return nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	req := func(requestID string) *workflowservice.StartWorkflowExecutionRequest {
		return &workflowservice.StartWorkflowExecutionRequest{
			Namespace: "default", WorkflowId: "dedup", RequestId: requestID, Identity: "test",
			WorkflowType: &common.WorkflowType{Name: wfName},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: testTaskQueue},
		}
	}
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	first, err := e.client.WorkflowService().StartWorkflowExecution(ctx, req("request-1"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.client.WorkflowService().StartWorkflowExecution(ctx, req("request-1"))
	if err != nil {
		t.Fatalf("repeated request: %v", err)
	}
	if again.GetRunId() != first.GetRunId() {
		t.Fatalf("repeated request got run %s, want %s", again.GetRunId(), first.GetRunId())
	}
	_, err = e.client.WorkflowService().StartWorkflowExecution(ctx, req("request-2"))
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if !errors.As(err, &already) || already.RunId != first.GetRunId() {
		t.Fatalf("another request: %v, want WorkflowExecutionAlreadyStarted for run %s", err, first.GetRunId())
	}
	if err := e.client.SignalWorkflow(ctx, "dedup", "", "done", nil); err != nil {
		t.Fatal(err)
	}
}

// TestWorkflowIDPolicies covers the reuse policies (a closed run) and
// TERMINATE_EXISTING (an open one).
func TestWorkflowIDPolicies(t *testing.T) {
	t.Parallel()
	const wfName = "policy-workflow"
	wf := func(ctx workflow.Context, mode string) (string, error) {
		switch mode {
		case "fail":
			return "", temporal.NewNonRetryableApplicationError("failed on purpose", "Purpose", nil)
		case "wait":
			workflow.GetSignalChannel(ctx, "done").Receive(ctx, nil)
		}
		return mode, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })
	opts := func(id string, reuse enumspb.WorkflowIdReusePolicy) client.StartWorkflowOptions {
		return client.StartWorkflowOptions{ID: id, TaskQueue: testTaskQueue, WorkflowIDReusePolicy: reuse, WorkflowExecutionErrorWhenAlreadyStarted: true}
	}
	start := func(o client.StartWorkflowOptions, mode string) (client.WorkflowRun, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		return e.client.ExecuteWorkflow(ctx, o, wfName, mode)
	}
	wantAlreadyStarted := func(what string, err error) {
		t.Helper()
		var already *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(err, &already) {
			t.Fatalf("%s: %v, want WorkflowExecutionAlreadyStarted", what, err)
		}
	}

	// REJECT_DUPLICATE: no new run after a closed one.
	run := startWorkflow(t, e, opts("reject", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE), wfName, "ok")
	_ = getWorkflowResult(t, run, nil)
	_, err := start(opts("reject", enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE), "ok")
	wantAlreadyStarted("REJECT_DUPLICATE after a completed run", err)

	// ALLOW_DUPLICATE_FAILED_ONLY: refused after a success, allowed after a failure.
	run = startWorkflow(t, e, opts("failed-only", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE), wfName, "ok")
	_ = getWorkflowResult(t, run, nil)
	_, err = start(opts("failed-only", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY), "ok")
	wantAlreadyStarted("ALLOW_DUPLICATE_FAILED_ONLY after a completed run", err)
	run = startWorkflow(t, e, opts("failed-only-2", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE), wfName, "fail")
	if err := getWorkflowResult(t, run, nil); err == nil {
		t.Fatal("the failing run succeeded")
	}
	run2, err := start(opts("failed-only-2", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY), "ok")
	if err != nil {
		t.Fatalf("ALLOW_DUPLICATE_FAILED_ONLY after a failed run: %v", err)
	}
	var out string
	if err := getWorkflowResult(t, run2, &out); err != nil || out != "ok" {
		t.Fatalf("second run: %q, %v", out, err)
	}

	// TERMINATE_EXISTING: the open run is terminated and a new one starts.
	old := startWorkflow(t, e, opts("terminate-existing", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE), wfName, "wait")
	o := opts("terminate-existing", enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE)
	o.WorkflowIDConflictPolicy = enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING
	fresh, err := start(o, "ok")
	if err != nil {
		t.Fatalf("TERMINATE_EXISTING: %v", err)
	}
	if fresh.GetRunID() == old.GetRunID() {
		t.Fatal("TERMINATE_EXISTING returned the open run")
	}
	var terminated *temporal.TerminatedError
	if err := getWorkflowResult(t, old, nil); !errors.As(err, &terminated) {
		t.Fatalf("the old run: %v, want TerminatedError", err)
	}
	if err := getWorkflowResult(t, fresh, &out); err != nil || out != "ok" {
		t.Fatalf("the new run: %q, %v", out, err)
	}
}

// TestContinueAsNewChain follows a chain of three runs: each run's history
// and status, the links between them, and the memo the first run set,
// which the later runs inherit.
func TestContinueAsNewChain(t *testing.T) {
	t.Parallel()
	const wfName = "chain-workflow"
	wf := func(ctx workflow.Context, n int) (int, error) {
		if n == 0 {
			if err := workflow.UpsertMemo(ctx, map[string]any{"owner": "chain"}); err != nil {
				return 0, err
			}
		}
		if n < 2 {
			return 0, workflow.NewContinueAsNewError(ctx, wfName, n+1)
		}
		return n * 10, nil
	}
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "chain"}, wfName, 0)
	runs := []string{run.GetRunID()} // Get follows the chain and moves GetRunID to the last run
	var out int
	if err := getWorkflowResult(t, run, &out); err != nil || out != 20 {
		t.Fatalf("chain result: %d, %v", out, err)
	}
	for {
		hist := collectHistory(t, e.client, "chain", runs[len(runs)-1])
		last := hist[len(hist)-1]
		if a := last.GetWorkflowExecutionContinuedAsNewEventAttributes(); a != nil {
			runs = append(runs, a.GetNewExecutionRunId())
			continue
		}
		if last.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED {
			t.Fatalf("run %s ended with %s", runs[len(runs)-1], last.GetEventType())
		}
		break
	}
	if len(runs) != 3 {
		t.Fatalf("runs = %v, want 3", runs)
	}
	for i, id := range runs {
		d := describeWorkflow(t, e.client, "chain", id)
		want := enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW
		if i == 2 {
			want = enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
		}
		if d.Status != want {
			t.Fatalf("run %d status %s, want %s", i, d.Status, want)
		}
		if d.RawResponse.GetWorkflowExecutionInfo().GetFirstRunId() != runs[0] {
			t.Fatalf("run %d first run %s, want %s", i, d.RawResponse.GetWorkflowExecutionInfo().GetFirstRunId(), runs[0])
		}
		if _, ok := d.Memo.GetFields()["owner"]; !ok {
			t.Fatalf("run %d has no memo owner", i)
		}
		started := collectHistory(t, e.client, "chain", id)[0].GetWorkflowExecutionStartedEventAttributes()
		if i > 0 && (started.GetContinuedExecutionRunId() != runs[i-1] || started.GetInitiator() != enumspb.CONTINUE_AS_NEW_INITIATOR_WORKFLOW) {
			t.Fatalf("run %d continued from %s (%s), want %s", i, started.GetContinuedExecutionRunId(), started.GetInitiator(), runs[i-1])
		}
	}
	current := describeWorkflow(t, e.client, "chain", "")
	if current.RawResponse.GetWorkflowExecutionInfo().GetExecution().GetRunId() != runs[2] {
		t.Fatal("the workflow ID does not point at the last run")
	}
}

// TestStartDelay delays the first task. As on a Temporal server, a signal
// waits for it, written before the task; SignalWithStart's signal to the
// delayed run ends the delay early.
func TestStartDelay(t *testing.T) {
	t.Parallel()
	const wfName = "delay-workflow"
	wf := func(ctx workflow.Context) error { return nil }
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })

	firstTask := func(id, runID string) time.Duration {
		hist := collectHistory(t, e.client, id, runID)
		for _, ev := range hist {
			if ev.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED {
				return ev.GetEventTime().AsTime().Sub(hist[0].GetEventTime().AsTime())
			}
		}
		t.Fatalf("%s: no workflow task", id)
		return 0
	}
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "delayed", StartDelay: 1500 * time.Millisecond}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	if d := firstTask("delayed", run.GetRunID()); d < 1500*time.Millisecond {
		t.Fatalf("first task after %s, want at least 1.5s", d)
	}
	if b := collectHistory(t, e.client, "delayed", run.GetRunID())[0].GetWorkflowExecutionStartedEventAttributes().GetFirstWorkflowTaskBackoff().AsDuration(); b != 1500*time.Millisecond {
		t.Fatalf("FirstWorkflowTaskBackoff = %s", b)
	}

	run = startWorkflow(t, e, client.StartWorkflowOptions{ID: "delayed-signaled", StartDelay: 1500 * time.Millisecond}, wfName)
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, "delayed-signaled", "", "wait", nil); err != nil {
		t.Fatal(err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	if d := firstTask("delayed-signaled", run.GetRunID()); d < 1500*time.Millisecond {
		t.Fatalf("a signal ended the delay: first task after %s", d)
	}
	if got := collectHistory(t, e.client, "delayed-signaled", run.GetRunID())[1].GetEventType(); got != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED {
		t.Fatalf("event 2 is %v, want the signal before the delayed task", got)
	}

	run = startWorkflow(t, e, client.StartWorkflowOptions{ID: "delayed-sws", StartDelay: 5 * time.Second}, wfName)
	sws, err := e.client.SignalWithStartWorkflow(ctx, "delayed-sws", "wake", nil,
		client.StartWorkflowOptions{TaskQueue: testTaskQueue, StartDelay: 5 * time.Second}, wfName)
	if err != nil {
		t.Fatal(err)
	}
	if sws.GetRunID() != run.GetRunID() {
		t.Fatalf("SignalWithStart started run %s, want the delayed run %s", sws.GetRunID(), run.GetRunID())
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	if d := firstTask("delayed-sws", run.GetRunID()); d > 2*time.Second {
		t.Fatalf("SignalWithStart did not end the delay: first task after %s", d)
	}
}

// TestTimerPrecision runs with romancy's default message check interval
// (5s): a run that waits for a timer comes back ahead of it and fires it
// on time instead of when romancy notices the expired wait.
func TestTimerPrecision(t *testing.T) {
	t.Parallel()
	const wfName = "precise-timer-workflow"
	wf := func(ctx workflow.Context, d time.Duration) error { return workflow.Sleep(ctx, d) }

	dir := t.TempDir()
	app := romancy.NewApp(romancy.WithDatabase(filepath.Join(dir, "t.db")), romancy.WithWorkerID("w1"),
		romancy.WithMessageCheckInterval(time.Second))
	fe := temporalcompat.New(app, temporalcompat.Options{TaskQueues: []string{testTaskQueue}, Logger: testLogger(), WaitInProcess: 4 * time.Second})
	fe.Start()
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(fe.ClientOptions(client.Options{Logger: tlog.NewStructuredLogger(testLogger())}))
	if err != nil {
		t.Fatal(err)
	}
	w := worker.New(c, testTaskQueue, worker.Options{})
	registerWorkflow(w, wfName, wf)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Stop(); c.Close(); fe.Stop(); _ = app.Shutdown(ctx) })

	for _, d := range []time.Duration{1500 * time.Millisecond, 6 * time.Second} {
		id := fmt.Sprintf("timer-%s", d)
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: testTaskQueue}, wfName, d)
		if err != nil {
			t.Fatal(err)
		}
		if err := run.Get(ctx, nil); err != nil {
			t.Fatal(err)
		}
		var startedAt, firedAt time.Time
		iter := c.GetWorkflowHistory(ctx, id, run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for iter.HasNext() {
			ev, err := iter.Next()
			if err != nil {
				t.Fatal(err)
			}
			switch ev.GetEventType() {
			case enumspb.EVENT_TYPE_TIMER_STARTED:
				startedAt = ev.GetEventTime().AsTime()
			case enumspb.EVENT_TYPE_TIMER_FIRED:
				firedAt = ev.GetEventTime().AsTime()
			}
		}
		if late := firedAt.Sub(startedAt) - d; late < 0 || late > 500*time.Millisecond {
			t.Fatalf("a %s timer fired %s after its time", d, late)
		}
	}
}

// TestHistoryOfUntakenTask: until a worker takes the first workflow task,
// the history has the task's scheduled event and no started event, as on a
// Temporal server.
func TestHistoryOfUntakenTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, "untaken", func(workflow.Context) error { return nil })
	})
	const id = "untaken-task"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id, TaskQueue: idleTaskQueue}, "untaken")
	waitForCondition(t, "the first task in flight", 5*time.Second, func() (bool, error) {
		events := collectHistory(t, e.client, id, run.GetRunID())
		if len(events) < 2 {
			return false, nil
		}
		if len(events) != 2 || events[1].GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED {
			return false, fmt.Errorf("%d events, the last %v; want [started, task scheduled]", len(events), events[len(events)-1].GetEventType())
		}
		return true, nil
	})
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.TerminateWorkflow(ctx, id, run.GetRunID(), "done"); err != nil {
		t.Fatal(err)
	}
}
