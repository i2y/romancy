package romancy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

func TestGetHistoryStats_CountsRecordedHistory(t *testing.T) {
	first := DefineActivity("history_stats_first_activity", func(ctx context.Context, input string) (string, error) {
		return "one", nil
	})
	second := DefineActivity("history_stats_second_activity", func(ctx context.Context, input string) (string, error) {
		return "two", nil
	})
	type counts struct {
		AtStart  int `json:"at_start"`
		AfterOne int `json:"after_one"`
		AfterTwo int `json:"after_two"`
	}
	wf := DefineWorkflow("history_stats_counts", func(ctx *WorkflowContext, _ struct{}) (counts, error) {
		atStart, err := GetHistoryStats(ctx)
		if err != nil {
			return counts{}, err
		}
		if _, err := first.Execute(ctx, ""); err != nil {
			return counts{}, err
		}
		afterOne, err := GetHistoryStats(ctx)
		if err != nil {
			return counts{}, err
		}
		if _, err := second.Execute(ctx, ""); err != nil {
			return counts{}, err
		}
		afterTwo, err := GetHistoryStats(ctx)
		if err != nil {
			return counts{}, err
		}
		return counts{AtStart: atStart.Events, AfterOne: afterOne.Events, AfterTwo: afterTwo.Events}, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusCompleted)

	result, err := GetWorkflowResult[counts](ctx, app, id)
	require.NoError(t, err)
	// Before each stats call the live history is: empty; the first stats
	// record plus the first activity; those plus the second stats record and
	// the second activity. The call's own record is written after it reads.
	require.Equal(t, counts{AtStart: 0, AfterOne: 2, AfterTwo: 4}, result.Output)
	stored, err := app.Storage().GetHistoryCount(ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(5), stored, "three stats records and two activity records")
}

func TestGetHistoryStats_ReplayReturnsFirstRunValue(t *testing.T) {
	var mu sync.Mutex
	var seen []int
	wf := DefineWorkflow("history_stats_replay", func(ctx *WorkflowContext, _ struct{}) (int, error) {
		stats, err := GetHistoryStats(ctx)
		if err != nil {
			return 0, err
		}
		mu.Lock()
		seen = append(seen, stats.Events)
		mu.Unlock()
		if err := Subscribe(ctx, "stats.approval", ModeDirect); err != nil {
			return 0, err
		}
		msg, err := Receive[string](ctx, "stats.approval")
		if err != nil {
			return 0, err
		}
		if msg.Data != "go" {
			return 0, ErrInvalidArgument
		}
		return stats.Events, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	require.NoError(t, SendToWorkflow(ctx, app, id, "stats.approval", "go"))
	requireStatus(t, app, id, storage.StatusCompleted)

	mu.Lock()
	gotSeen := append([]int(nil), seen...)
	mu.Unlock()
	require.Equal(t, []int{0, 0}, gotSeen, "the replayed stats call must return the first run's value")
	stored, err := app.Storage().GetHistoryCount(ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(2), stored, "the stats record and the message delivery")
	result, err := GetWorkflowResult[int](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, 0, result.Output)
}

func TestGetHistoryStats_RecurStartsANewHistory(t *testing.T) {
	activity := DefineActivity("history_stats_recur_activity", func(ctx context.Context, input string) (string, error) {
		return input, nil
	})
	type input struct {
		N int `json:"n"`
	}
	wf := DefineWorkflow("history_stats_recur", func(ctx *WorkflowContext, in input) (int, error) {
		if in.N == 0 {
			if _, err := activity.Execute(ctx, "x"); err != nil {
				return 0, err
			}
			_, err := Recur(ctx, input{N: 1})
			return 0, err
		}
		stats, err := GetHistoryStats(ctx)
		if err != nil {
			return 0, err
		}
		return stats.Events, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) },
		WithRecurCheckInterval(20*time.Millisecond))
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, input{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusCompleted)

	result, err := GetWorkflowResult[int](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, 1, result.Output, "the new iteration's history holds only the record of the Recur")
	stored, err := app.Storage().GetHistoryCount(ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(2), stored, "the recur bootstrap record plus the stats record remain stored")
}

func TestGetHistoryStats_InActivityBody(t *testing.T) {
	var mu sync.Mutex
	var inside HistoryStats
	var insideErr error
	activity := DefineActivity("history_stats_body_activity", func(ctx context.Context, input string) (string, error) {
		stats, err := GetHistoryStats(GetWorkflowContext(ctx))
		mu.Lock()
		inside = stats
		insideErr = err
		mu.Unlock()
		return input, nil
	})
	wf := DefineWorkflow("history_stats_activity_body", func(ctx *WorkflowContext, _ struct{}) (bool, error) {
		if _, err := GetHistoryStats(ctx); err != nil {
			return false, err
		}
		if _, err := activity.Execute(ctx, "done"); err != nil {
			return false, err
		}
		return true, nil
	})
	app := startTargetedTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusCompleted)

	mu.Lock()
	gotStats, gotErr := inside, insideErr
	mu.Unlock()
	require.NoError(t, gotErr)
	require.Equal(t, 1, gotStats.Events, "the workflow's first stats record is already in history")
	require.Positive(t, gotStats.Bytes)
	stored, err := app.Storage().GetHistoryCount(ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(2), stored, "the activity-body read adds no history event")
}
