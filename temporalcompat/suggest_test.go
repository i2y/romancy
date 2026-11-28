package temporalcompat_test

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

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
// continue-as-new with the reasons. The workflow sees the same, also on
// replay.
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
				var want []workflow.ContinueAsNewSuggestedReason
				if size >= sizeLimit {
					want = append(want, workflow.ContinueAsNewSuggestedReasonHistorySizeTooLarge)
				}
				if ev.GetEventId() >= countLimit {
					want = append(want, workflow.ContinueAsNewSuggestedReasonTooManyHistoryEvents)
				}
				got := make([]workflow.ContinueAsNewSuggestedReason, 0, len(a.GetSuggestContinueAsNewReasons()))
				for _, r := range a.GetSuggestContinueAsNewReasons() {
					got = append(got, workflow.ContinueAsNewSuggestedReason(r))
				}
				if a.GetHistorySizeBytes() != size || a.GetSuggestContinueAsNew() != (len(want) > 0) || !slices.Equal(got, want) {
					t.Errorf("started event %d: size %d, suggested %v %v; want %d, %v %v", ev.GetEventId(),
						a.GetHistorySizeBytes(), a.GetSuggestContinueAsNew(), got, size, len(want) > 0, want)
				}
				if task >= len(seen.Sizes) {
					t.Fatalf("started event %d: the workflow saw only %d tasks", ev.GetEventId(), len(seen.Sizes))
				}
				if seen.Sizes[task] != int(size) || seen.Suggested[task] != (len(want) > 0) || !slices.Equal(seen.Reasons[task], want) {
					t.Errorf("task %d: the workflow saw size %d, suggested %v %v; want %d, %v %v", task,
						seen.Sizes[task], seen.Suggested[task], seen.Reasons[task], size, len(want) > 0, want)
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
