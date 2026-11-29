package temporalcompat_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// counterWF sums the "add" signals until a "stop" signal; its queries read
// the sum, echo their arguments, or fail.
func counterWF(ctx workflow.Context, failAtEnd bool) (int, error) {
	sum := 0
	if err := workflow.SetQueryHandler(ctx, "sum", func() (int, error) { return sum, nil }); err != nil {
		return 0, err
	}
	if err := workflow.SetQueryHandler(ctx, "echo", func(a string, b int) (string, error) {
		return fmt.Sprintf("%s-%d-%d", a, b, sum), nil
	}); err != nil {
		return 0, err
	}
	if err := workflow.SetQueryHandler(ctx, "broken", func() (int, error) {
		return 0, errors.New("the handler failed")
	}); err != nil {
		return 0, err
	}
	add := workflow.GetSignalChannel(ctx, "add")
	stop := workflow.GetSignalChannel(ctx, "stop")
	for done := false; !done; {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(add, func(c workflow.ReceiveChannel, _ bool) {
			var n int
			c.Receive(ctx, &n)
			sum += n
		})
		sel.AddReceive(stop, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, nil)
			done = true
		})
		sel.Select(ctx)
	}
	if failAtEnd {
		return 0, temporal.NewNonRetryableApplicationError("failed at the end", "End", nil)
	}
	return sum, nil
}

func query[T any](t *testing.T, c client.Client, wfID, runID, name string, args ...any) (T, error) {
	t.Helper()
	var out T
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	v, err := c.QueryWorkflow(ctx, wfID, runID, name, args...)
	if err != nil {
		return out, err
	}
	return out, v.Get(&out)
}

// TestQueryAfterSignal sends signals and queries at once: each query sees
// every signal sent before it, as on a Temporal server (the query waits
// for the workflow task that delivers them).
func TestQueryAfterSignal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "counter", counterWF) })
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "counter"}, "counter", false)
	want := 0
	for i := 1; i <= 20; i++ {
		ctx, cancel := rpcCtx(5 * time.Second)
		if err := e.client.SignalWorkflow(ctx, "counter", "", "add", i); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		want += i
		got, err := query[int](t, e.client, "counter", "", "sum")
		if err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
		if got != want {
			t.Fatalf("query after signal %d = %d, want %d", i, got, want)
		}
	}
	got, err := query[string](t, e.client, "counter", run.GetRunID(), "echo", "x", 7)
	if err != nil || got != fmt.Sprintf("x-7-%d", want) {
		t.Fatalf("echo = %q, %v", got, err)
	}

	// A handler that fails, and a query type nobody handles.
	_, err = query[int](t, e.client, "counter", "", "broken")
	var failed *serviceerror.QueryFailed
	if !errors.As(err, &failed) || !strings.Contains(failed.Error(), "the handler failed") {
		t.Fatalf("broken query: %v, want QueryFailed", err)
	}
	_, err = query[int](t, e.client, "counter", "", "nope")
	if !errors.As(err, &failed) || !strings.Contains(failed.Error(), "nope") {
		t.Fatalf("unknown query: %v, want QueryFailed naming it", err)
	}
	// The SDK's built-in stack trace query.
	trace, err := query[string](t, e.client, "counter", "", "__stack_trace")
	if err != nil || !strings.Contains(trace, "coroutine") {
		t.Fatalf("stack trace: %q, %v", trace, err)
	}

	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, "counter", "", "stop", nil); err != nil {
		t.Fatal(err)
	}
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	// A closed workflow: the worker replays its history.
	if got, err := query[int](t, e.client, "counter", "", "sum"); err != nil || got != want {
		t.Fatalf("query of the closed workflow = %d, %v", got, err)
	}
}

// TestQueryRejectConditions refuses queries on closed workflows.
func TestQueryRejectConditions(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "counter", counterWF) })
	stop := func(id string, failAtEnd bool) {
		t.Helper()
		run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id}, "counter", failAtEnd)
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		if err := e.client.SignalWorkflow(ctx, id, "", "stop", nil); err != nil {
			t.Fatal(err)
		}
		_ = getWorkflowResult(t, run, nil)
	}
	stop("completed", false)
	stop("failed", true)
	ask := func(id string, cond enumspb.QueryRejectCondition) *client.QueryWorkflowWithOptionsResponse {
		t.Helper()
		ctx, cancel := rpcCtx(10 * time.Second)
		defer cancel()
		res, err := e.client.QueryWorkflowWithOptions(ctx, &client.QueryWorkflowWithOptionsRequest{
			WorkflowID: id, QueryType: "sum", QueryRejectCondition: cond,
		})
		if err != nil {
			t.Fatalf("query %s with %s: %v", id, cond, err)
		}
		return res
	}
	if res := ask("completed", enumspb.QUERY_REJECT_CONDITION_NOT_OPEN); res.QueryRejected.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED {
		t.Fatalf("NOT_OPEN on a completed workflow: %+v", res)
	}
	if res := ask("completed", enumspb.QUERY_REJECT_CONDITION_NOT_COMPLETED_CLEANLY); res.QueryRejected != nil {
		t.Fatalf("NOT_COMPLETED_CLEANLY on a completed workflow was rejected: %+v", res.QueryRejected)
	}
	if res := ask("failed", enumspb.QUERY_REJECT_CONDITION_NOT_COMPLETED_CLEANLY); res.QueryRejected.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_FAILED {
		t.Fatalf("NOT_COMPLETED_CLEANLY on a failed workflow: %+v", res)
	}
	if res := ask("failed", enumspb.QUERY_REJECT_CONDITION_NONE); res.QueryRejected != nil {
		t.Fatalf("NONE was rejected: %+v", res.QueryRejected)
	}
}

// TestQueryAfterWorkerRestart queries a workflow whose worker shut down:
// a new worker answers from the full history at once.
func TestQueryAfterWorkerRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "counter", counterWF) })
	startWorkflow(t, e, client.StartWorkflowOptions{ID: "restart"}, "counter", false)
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := e.client.SignalWorkflow(ctx, "restart", "", "add", 5); err != nil {
		t.Fatal(err)
	}
	if got, err := query[int](t, e.client, "restart", "", "sum"); err != nil || got != 5 {
		t.Fatalf("sum = %d, %v", got, err)
	}
	e.worker.Stop()
	w := worker.New(e.client, testTaskQueue, worker.Options{})
	registerWorkflow(w, "counter", counterWF)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	start := time.Now()
	if got, err := query[int](t, e.client, "restart", "", "sum"); err != nil || got != 5 {
		t.Fatalf("sum from the new worker = %d, %v", got, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the query took %s: it waited for the stopped worker's sticky queue", d)
	}
	if err := e.client.SignalWorkflow(ctx, "restart", "", "stop", nil); err != nil {
		t.Fatal(err)
	}
}

// TestQueryNotReady queries a workflow no worker has run: as on a Temporal
// server, the query waits for the first workflow task until its deadline
// (DeadlineExceeded), as the server buffers it.
func TestQueryNotReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil) // the worker registers nothing on this queue
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if _, err := e.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "unready", TaskQueue: "nobody"}, "counter", false); err != nil {
		t.Fatal(err)
	}
	qctx, qcancel := rpcCtx(2 * time.Second)
	defer qcancel()
	start := time.Now()
	_, err := e.client.QueryWorkflow(qctx, "unready", "", "sum")
	var timedOut *serviceerror.DeadlineExceeded
	if !errors.As(err, &timedOut) {
		t.Fatalf("query: %v (%T), want DeadlineExceeded", err, err)
	}
	if d := time.Since(start); d < 1900*time.Millisecond {
		t.Fatalf("the query returned after %s, before its deadline", d)
	}
}
