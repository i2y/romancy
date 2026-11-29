package temporalcompat_test

import (
	"cmp"
	"context"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy/temporalcompat"
)

// hintsSeen is what hintWorkflow saw in each of its workflow tasks.
type hintsSeen struct {
	Sizes     []int
	Suggested []bool
	Reasons   [][]workflow.ContinueAsNewSuggestedReason
}

// hintWorkflow runs activities, at most limit of them, until a workflow
// task suggests continue-as-new.
func hintWorkflow(ctx workflow.Context, limit int) (hintsSeen, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
	var seen hintsSeen
	for i := 0; ; i++ {
		info := workflow.GetInfo(ctx)
		seen.Sizes = append(seen.Sizes, info.GetCurrentHistorySize())
		seen.Suggested = append(seen.Suggested, info.GetContinueAsNewSuggested())
		seen.Reasons = append(seen.Reasons, info.GetContinueAsNewSuggestedReasons())
		if info.GetContinueAsNewSuggested() || i == limit {
			return seen, nil
		}
		if err := workflow.ExecuteActivity(ctx, "hint-echo", strings.Repeat("x", 200)).Get(ctx, nil); err != nil {
			return seen, err
		}
	}
}

// TestContinueAsNewSuggested checks the started event of each workflow task
// against a Temporal server's: it carries the size of the history before it
// and, once the history is as large or as long as the limits, suggests
// continue-as-new. A Temporal server v1.28 gives no reasons (its API has no
// SuggestContinueAsNewReasons). The workflow sees the same, also on replay.
func TestContinueAsNewSuggested(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		size, count int64 // the frontend's limits; 0 takes the server's default
		suggested   bool  // the run ends on a suggestion, not after 3 activities
	}{
		{name: "defaults"},
		{name: "length", count: 20, suggested: true},
		{name: "size", size: 3000, suggested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnvWith(t, func(o *temporalcompat.Options) {
				o.HistorySizeSuggestContinueAsNew, o.HistoryCountSuggestContinueAsNew = tc.size, tc.count
			}, worker.Options{}, func(reg worker.Registry) {
				registerWorkflow(reg, "hint", hintWorkflow)
				registerActivity(reg, "hint-echo", func(_ context.Context, s string) (string, error) { return s, nil })
			})
			limit := 3
			if tc.suggested {
				limit = 50
			}
			run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "hint-" + tc.name}, "hint", limit)
			var seen hintsSeen
			if err := getWorkflowResult(t, run, &seen); err != nil {
				t.Fatalf("hint workflow: %v", err)
			}
			sizeLimit, countLimit := cmp.Or(tc.size, 4*1024*1024), cmp.Or(tc.count, 4*1024)
			events := collectHistory(t, e.client, run.GetID(), run.GetRunID())
			task := 0
			for i, ev := range events {
				a := ev.GetWorkflowTaskStartedEventAttributes()
				if a == nil {
					continue
				}
				size := int64(proto.Size(&historypb.History{Events: events[:i]}))
				want := size >= sizeLimit || ev.GetEventId() >= countLimit
				if a.GetHistorySizeBytes() != size || a.GetSuggestContinueAsNew() != want || len(a.GetSuggestContinueAsNewReasons()) > 0 {
					t.Errorf("started event %d: size %d, suggested %v %v; want %d, %v and no reasons", ev.GetEventId(),
						a.GetHistorySizeBytes(), a.GetSuggestContinueAsNew(), a.GetSuggestContinueAsNewReasons(), size, want)
				}
				if task >= len(seen.Sizes) {
					t.Fatalf("started event %d: the workflow saw only %d tasks", ev.GetEventId(), len(seen.Sizes))
				}
				if seen.Sizes[task] != int(size) || seen.Suggested[task] != want || len(seen.Reasons[task]) > 0 {
					t.Errorf("task %d: the workflow saw size %d, suggested %v %v; want %d, %v and no reasons", task,
						seen.Sizes[task], seen.Suggested[task], seen.Reasons[task], size, want)
				}
				task++
			}
			if task != len(seen.Sizes) {
				t.Errorf("%d started events, the workflow saw %d tasks", task, len(seen.Sizes))
			}
			if got := seen.Suggested[len(seen.Suggested)-1]; got != tc.suggested {
				t.Errorf("the last task suggested continue-as-new: %v, want %v", got, tc.suggested)
			}
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(hintWorkflow, workflow.RegisterOptions{Name: "hint"})
			if err := replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: events}); err != nil {
				t.Errorf("replay: %v", err)
			}
		})
	}
}

// TestContinueAsNewSuggestedWhenTaskStarts: as on a Temporal server
// (AddWorkflowTaskStartedEvent, getHistorySizeInfo), a workflow task's
// started event suggests continue-as-new from the limits when a worker
// starts the task, not when the task is scheduled. A limit that changes
// while a task waits for a worker applies to it, for a retry (a transient
// attempt 2) and for a first attempt.
func TestContinueAsNewSuggestedWhenTaskStarts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	defer temporalcompat.SetHistorySizeSuggestContinueAsNew(e.frontend, 1)()
	h := newHandWorker(t, e)
	const wfID = "suggest-when-started"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "suggest-workflow")
	terminateAtEnd(t, e, wfID, run.GetRunID())
	suggested := func(events []*historypb.HistoryEvent) bool {
		t.Helper()
		last := events[len(events)-1]
		if last.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED {
			t.Fatalf("the task's history ends with %v", last.GetEventType())
		}
		return last.GetWorkflowTaskStartedEventAttributes().GetSuggestContinueAsNew()
	}
	// waitScheduled waits until attempt of the run's next task waits for a
	// worker: its events are laid out then.
	waitScheduled := func(what string, attempt int32) {
		t.Helper()
		waitForCondition(t, what, 5*time.Second, func() (bool, error) {
			wt := describeWorkflow(t, e.client, wfID, run.GetRunID()).RawResponse.GetPendingWorkflowTask()
			return wt.GetState() == enumspb.PENDING_WORKFLOW_TASK_STATE_SCHEDULED && wt.GetAttempt() == attempt, nil
		})
	}

	first := h.poll(1)
	if !suggested(first.GetHistory().GetEvents()) {
		t.Fatal("the first task does not suggest continue-as-new at a limit of 1 byte")
	}
	h.fail(first)
	waitScheduled("the retry scheduled", 2)
	restore := temporalcompat.SetHistorySizeSuggestContinueAsNew(e.frontend, 1<<40)
	second := h.poll(2)
	if suggested(second.GetHistory().GetEvents()) {
		t.Fatal("the retry suggests continue-as-new: the limit rose before it started")
	}
	if err := h.complete(second); err != nil {
		t.Fatalf("complete the retry: %v", err)
	}
	if err := h.signal(wfID, "s"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitScheduled("the signal's task scheduled", 1)
	restore() // back to 1 byte
	if !suggested(h.poll(1).GetHistory().GetEvents()) {
		t.Fatal("the signal's task does not suggest continue-as-new: the limit fell before it started")
	}
}
