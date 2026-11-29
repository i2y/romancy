package temporalcompat_test

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/worker"

	"github.com/i2y/romancy/temporalcompat"
)

// lockedBuffer is a log destination that handlers may write from several
// goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestPollOfAnUnservedQueueWarnsOnce: a worker that polls a process for the
// workflow tasks of a queue whose executions the process does not run
// (Options.TaskQueues) gets none of them, and the process logs a warning,
// once per queue. Polls of a served queue and of a sticky queue log
// nothing.
func TestPollOfAnUnservedQueueWarnsOnce(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	e := newEnvWith(t, func(o *temporalcompat.Options) {
		o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}, worker.Options{}, func(worker.Registry) {})
	h := newHandWorker(t, e)
	h.pollNothing("unserved-tq", enumspb.TASK_QUEUE_KIND_NORMAL)
	h.pollNothing("unserved-tq", enumspb.TASK_QUEUE_KIND_UNSPECIFIED) // a normal queue too
	h.pollNothing(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL)
	h.pollNothing("worker-sticky-tq", enumspb.TASK_QUEUE_KIND_STICKY)
	var warnings []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "Options.TaskQueues") {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "task_queue=unserved-tq") || !strings.Contains(warnings[0], "identity="+handIdentity) {
		t.Fatalf("warnings %q, want one for unserved-tq polled by %s", warnings, handIdentity)
	}
}
