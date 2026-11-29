package temporalcompat_test

// Ported from go.temporal.io/server tests/task_queue_test.go (v1.28.1).
// TestTaskQueueRateLimit is present but skips: it configures matching
// partitions and dispatch rate limits, for which temporalcompat has no
// options.

import (
	"testing"
)

func TestSrvTaskQueueTaskQueueRateLimit(t *testing.T) {
	t.Skip("temporalcompat: no option for MatchingNumTaskqueueWritePartitions")
}
