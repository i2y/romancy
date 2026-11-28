package temporalcompat

import (
	"strings"
	"testing"
	"unicode/utf8"

	failurepb "go.temporal.io/api/failure/v1"
)

func TestTruncateFailureLongMessageAndUTF8Cut(t *testing.T) {
	t.Parallel()
	// Nine ASCII bytes, then a two-byte rune straddling the ten-byte cut.
	message := strings.Repeat("x", 9) + "é" + strings.Repeat("y", 100)
	truncated := truncateFailure(&failurepb.Failure{Message: message}, 10)
	if truncated.GetMessage() != strings.Repeat("x", 9) {
		t.Fatalf("message = %q, want the nine complete bytes before the multi-byte rune", truncated.GetMessage())
	}
	if !utf8.ValidString(truncated.GetMessage()) {
		t.Fatalf("truncated message is not valid UTF-8: %q", truncated.GetMessage())
	}
}

func TestTruncateFailureNestedFailures(t *testing.T) {
	t.Parallel()
	cause := &failurepb.Failure{
		Source:     "server-source",
		Message:    "server cause",
		StackTrace: "server stack",
		FailureInfo: &failurepb.Failure_ServerFailureInfo{ServerFailureInfo: &failurepb.ServerFailureInfo{
			NonRetryable: true,
		}},
	}
	root := &failurepb.Failure{
		Source:     "root-source",
		Message:    "root message",
		StackTrace: "root stack",
		Cause:      cause,
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type:         "ApplicationType",
			NonRetryable: true,
		}},
	}
	truncated := truncateFailure(root, 500)
	app := truncated.GetApplicationFailureInfo()
	if app == nil || app.GetType() != "ApplicationType" || !app.GetNonRetryable() {
		t.Fatalf("application failure info = %+v, want the type and non-retryable flag kept", app)
	}
	if truncated.GetSource() != "root-source" || truncated.GetMessage() != "root message" || truncated.GetStackTrace() != "root stack" {
		t.Fatalf("small fields changed: %+v", truncated)
	}
	gotCause := truncated.GetCause()
	if gotCause == nil {
		t.Fatal("the cause was dropped although the size and depth budgets allowed it")
	}
	server := gotCause.GetServerFailureInfo()
	if server == nil || !server.GetNonRetryable() {
		t.Fatalf("server failure info = %+v, want the non-retryable flag kept", server)
	}
	if gotCause.GetMessage() != "server cause" || gotCause.GetSource() != "server-source" {
		t.Fatalf("truncated cause = %+v", gotCause)
	}
}

func TestTruncateFailureDepth(t *testing.T) {
	t.Parallel()
	const chainLen = 30
	var root *failurepb.Failure
	for i := chainLen - 1; i >= 0; i-- {
		root = &failurepb.Failure{
			Message:     "n",
			Cause:       root,
			FailureInfo: &failurepb.Failure_ServerFailureInfo{ServerFailureInfo: &failurepb.ServerFailureInfo{}},
		}
	}
	truncated := truncateFailure(root, 1000)
	depth := 0
	for cur := truncated; cur != nil; cur = cur.Cause {
		depth++
	}
	// Truncate starts at depth 20; depth 1 still includes one cause at
	// depth 0, so the result is the root plus twenty causes.
	if depth != 21 {
		t.Fatalf("truncated chain depth = %d, want 21", depth)
	}
}

func TestTruncateFailureNil(t *testing.T) {
	t.Parallel()
	if got := truncateFailure(nil, 100); got != nil {
		t.Fatalf("truncateFailure(nil) = %+v, want nil", got)
	}
}
