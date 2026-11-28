package temporalcompat_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/temporalcompat"
)

func smokeGreet(_ context.Context, name string) (string, error) { return "hello " + name, nil }

func smokeWorkflow(ctx workflow.Context, name string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
	var greeting string
	if err := workflow.ExecuteActivity(ctx, smokeGreet, name).Get(ctx, &greeting); err != nil {
		return "", err
	}
	var suffix string
	workflow.GetSignalChannel(ctx, "suffix").Receive(ctx, &suffix)
	return greeting + suffix, nil
}

// TestSmoke runs an unmodified Temporal SDK client and worker against the
// frontend: an activity, then a signal the run suspends for.
func TestSmoke(t *testing.T) {
	dir := t.TempDir()
	app := romancy.NewApp(
		romancy.WithDatabase(filepath.Join(dir, "smoke.db")),
		romancy.WithWorkerID("smoke"),
		romancy.WithMessageCheckInterval(200*time.Millisecond),
		romancy.WithWorkflowResumptionInterval(200*time.Millisecond),
	)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	fe := temporalcompat.New(app, temporalcompat.Options{TaskQueues: []string{"smoke"}, Logger: quiet})
	fe.Start()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(fe.ClientOptions(client.Options{Logger: tlog.NewStructuredLogger(quiet)}))
	if err != nil {
		t.Fatal(err)
	}
	w := worker.New(c, "smoke", worker.Options{})
	w.RegisterWorkflow(smokeWorkflow)
	w.RegisterActivity(smokeGreet)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.Stop()
		c.Close()
		fe.Stop()
		_ = app.Shutdown(context.Background())
	})

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "smoke-1", TaskQueue: "smoke"}, smokeWorkflow, "romancy")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SignalWorkflow(ctx, "smoke-1", "", "suffix", "!"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := run.Get(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if got != "hello romancy!" {
		t.Fatalf("result = %q, want %q", got, "hello romancy!")
	}
}
