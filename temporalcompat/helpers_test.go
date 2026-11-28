package temporalcompat_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/temporalcompat"
)

const testTaskQueue = "tq"

// idleTaskQueue is a task queue the frontend serves and no worker polls:
// its workflow tasks stay scheduled.
const idleTaskQueue = "tq-idle"

type env struct {
	app      *romancy.App
	frontend *temporalcompat.Frontend
	client   client.Client
	worker   worker.Worker
	stop     func() // stops the process; the test's cleanup does too
}

func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newEnv(t *testing.T, register func(worker.Registry)) *env {
	t.Helper()
	return newEnvWithWorkerOptions(t, worker.Options{}, register)
}

func newEnvWithWorkerOptions(t *testing.T, opts worker.Options, register func(worker.Registry)) *env {
	t.Helper()
	return newEnvWith(t, nil, opts, register)
}

// newEnvWith is newEnvWithWorkerOptions with the frontend's options changed
// by adjust.
func newEnvWith(t *testing.T, adjust func(*temporalcompat.Options), opts worker.Options, register func(worker.Registry)) *env {
	t.Helper()
	return newEnvIn(t, t.TempDir(), adjust, opts, register)
}

// newEnvIn is newEnvWith on the database in dir: an env on the database of
// one that stopped (env.stop) is that process restarted.
func newEnvIn(t *testing.T, dir string, adjust func(*temporalcompat.Options), opts worker.Options, register func(worker.Registry)) *env {
	t.Helper()
	app := romancy.NewApp(
		romancy.WithDatabase(filepath.Join(dir, "t.db")),
		romancy.WithWorkerID("w1"),
		romancy.WithMessageCheckInterval(200*time.Millisecond),
		romancy.WithWorkflowResumptionInterval(200*time.Millisecond),
	)
	feOpts := temporalcompat.Options{
		TaskQueues: []string{testTaskQueue, idleTaskQueue},
		Logger:     testLogger(),
	}
	if adjust != nil {
		adjust(&feOpts)
	}
	fe := temporalcompat.New(app, feOpts)
	fe.Start()
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("start romancy app: %v", err)
	}
	c, err := client.Dial(fe.ClientOptions(client.Options{Logger: tlog.NewStructuredLogger(testLogger())}))
	if err != nil {
		_ = app.Shutdown(context.Background())
		fe.Stop()
		t.Fatalf("dial temporal frontend: %v", err)
	}
	w := worker.New(c, testTaskQueue, opts)
	if register != nil {
		register(w)
	}
	if err := w.Start(); err != nil {
		c.Close()
		fe.Stop()
		_ = app.Shutdown(context.Background())
		t.Fatalf("start temporal worker: %v", err)
	}
	var once sync.Once
	e := &env{app: app, frontend: fe, client: c, worker: w, stop: func() {
		once.Do(func() {
			w.Stop()
			c.Close()
			fe.Stop()
			_ = app.Shutdown(context.Background())
		})
	}}
	t.Cleanup(e.stop)
	return e
}

func registerWorkflow(reg worker.Registry, name string, fn any) {
	reg.RegisterWorkflowWithOptions(fn, workflow.RegisterOptions{Name: name})
}

func registerActivity(reg worker.Registry, name string, fn any) {
	reg.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
}

func rpcCtx(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func startWorkflow(t *testing.T, e *env, options client.StartWorkflowOptions, wf any, args ...any) client.WorkflowRun {
	t.Helper()
	if options.TaskQueue == "" {
		options.TaskQueue = testTaskQueue
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	run, err := e.client.ExecuteWorkflow(ctx, options, wf, args...)
	if err != nil {
		t.Fatalf("start workflow %q: %v", options.ID, err)
	}
	return run
}

func getWorkflowResult(t *testing.T, run client.WorkflowRun, out any) error {
	t.Helper()
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()
	return run.Get(ctx, out)
}

func describeWorkflow(t *testing.T, c client.Client, workflowID, runID string) *client.WorkflowExecutionDescription {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	d, err := c.DescribeWorkflow(ctx, workflowID, runID)
	if err != nil {
		t.Fatalf("describe workflow %q: %v", workflowID, err)
	}
	return d
}

func collectHistory(t *testing.T, c client.Client, workflowID, runID string) []*historypb.HistoryEvent {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	iter := c.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var events []*historypb.HistoryEvent
	for iter.HasNext() {
		ev, err := iter.Next()
		if err != nil {
			t.Fatalf("iterate history of %q: %v", workflowID, err)
		}
		events = append(events, ev)
	}
	return events
}

func waitForCondition(t *testing.T, what string, timeout time.Duration, check func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := check()
		if err != nil {
			lastErr = err
		} else if ok {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("timed out waiting for %s (last error: %v)", what, lastErr)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func receiveWithTimeout[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}
