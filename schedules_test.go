package romancy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

func testScheduleDefinition(id string) scheduleDefinition {
	return scheduleDefinition{
		ID:        id,
		Workflow:  "scheduled_workflow",
		Framework: FrameworkGo,
		Overlap:   OverlapSkip,
	}
}

func TestScheduleFirstFireAfterEvery(t *testing.T) {
	epoch := time.Unix(0, 0).UTC()

	t.Run("without offset", func(t *testing.T) {
		def := testScheduleDefinition("every-plain")
		def.Every = 10 * time.Second

		next, ok, err := firstScheduleFireAfter(def, epoch.Add(5*time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch.Add(10*time.Second), next)

		// A fire time itself is in the past for the strict "after" relation.
		next, ok, err = firstScheduleFireAfter(def, epoch.Add(10*time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch.Add(20*time.Second), next)

		next, ok, err = firstScheduleFireAfter(def, epoch.Add(-5*time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch, next)
	})

	t.Run("with offset", func(t *testing.T) {
		def := testScheduleDefinition("every-offset")
		def.Every = 10 * time.Second
		def.Offset = 2 * time.Second

		next, ok, err := firstScheduleFireAfter(def, epoch.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch.Add(2*time.Second), next)

		next, ok, err = firstScheduleFireAfter(def, epoch.Add(2*time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch.Add(12*time.Second), next)

		next, ok, err = firstScheduleFireAfter(def, epoch.Add(11*time.Second+999*time.Millisecond))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, epoch.Add(12*time.Second), next)
	})
}

func TestScheduleFirstFireAfterCronInTimeZone(t *testing.T) {
	def := testScheduleDefinition("cron-ny")
	def.Cron = "30 9 * * *"
	def.TimeZone = "America/New_York"

	start := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	want := time.Date(2026, time.July, 1, 13, 30, 0, 0, time.UTC) // 09:30 EDT
	next, ok, err := firstScheduleFireAfter(def, start)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want, next)

	next, ok, err = firstScheduleFireAfter(def, want)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want.AddDate(0, 0, 1), next)
}

func testDueState(def scheduleDefinition, lastFire time.Time) scheduleState {
	return scheduleState{
		Definition: def,
		CreatedAt:  lastFire,
		UpdatedAt:  lastFire,
		LastFire:   lastFire,
	}
}

func TestPlanScheduleDue(t *testing.T) {
	epoch := time.Unix(0, 0).UTC()
	newDef := func() scheduleDefinition {
		def := testScheduleDefinition("due")
		def.Every = 10 * time.Second
		return def
	}

	t.Run("no due fire", func(t *testing.T) {
		state := testDueState(newDef(), epoch)
		plan, err := planScheduleDue(state, epoch.Add(5*time.Second))
		require.NoError(t, err)
		require.False(t, plan.Changed)
		require.False(t, plan.Start)
		require.Equal(t, epoch, plan.State.LastFire)
	})

	t.Run("one due fire starts", func(t *testing.T) {
		state := testDueState(newDef(), epoch)
		now := epoch.Add(10 * time.Second)
		plan, err := planScheduleDue(state, now)
		require.NoError(t, err)
		require.True(t, plan.Changed)
		require.True(t, plan.Start)
		require.Equal(t, epoch.Add(10*time.Second), plan.StartFire)
		require.Equal(t, now, plan.State.LastFire)
		require.Zero(t, plan.State.Missed)
	})

	t.Run("only latest of several starts and the rest are missed", func(t *testing.T) {
		state := testDueState(newDef(), epoch)
		now := epoch.Add(35 * time.Second)
		plan, err := planScheduleDue(state, now)
		require.NoError(t, err)
		require.True(t, plan.Start)
		require.Equal(t, epoch.Add(30*time.Second), plan.StartFire)
		require.Equal(t, int64(2), plan.State.Missed) // +10s and +20s
		require.Equal(t, now, plan.State.LastFire)
	})

	t.Run("latest fire inside the catch-up window starts", func(t *testing.T) {
		def := newDef()
		def.Every = 30 * time.Second
		def.CatchupWindow = 10 * time.Second
		state := testDueState(def, epoch)
		now := epoch.Add(65 * time.Second) // latest is +60s, five seconds late
		plan, err := planScheduleDue(state, now)
		require.NoError(t, err)
		require.True(t, plan.Start)
		require.Equal(t, epoch.Add(60*time.Second), plan.StartFire)
		require.Equal(t, int64(1), plan.State.Missed)
	})

	t.Run("latest fire outside the catch-up window is missed", func(t *testing.T) {
		def := newDef()
		def.Every = 30 * time.Second
		def.CatchupWindow = 10 * time.Second
		state := testDueState(def, epoch)
		now := epoch.Add(71 * time.Second) // latest is +60s, eleven seconds late
		plan, err := planScheduleDue(state, now)
		require.NoError(t, err)
		require.False(t, plan.Start)
		require.Equal(t, int64(2), plan.State.Missed) // +30s and +60s
		require.Equal(t, now, plan.State.LastFire)
	})

	t.Run("paused starts and counts nothing", func(t *testing.T) {
		def := newDef()
		def.Paused = true
		state := testDueState(def, epoch)
		plan, err := planScheduleDue(state, epoch.Add(35*time.Second))
		require.NoError(t, err)
		require.False(t, plan.Changed)
		require.False(t, plan.Start)
		require.Zero(t, plan.State.Missed)
		require.Equal(t, epoch, plan.State.LastFire)
	})
}

func startScheduleTestApp(t *testing.T, register func(app *App), opts ...Option) *App {
	t.Helper()
	base := []Option{
		WithWorkflowResumptionInterval(20 * time.Millisecond),
		WithRecurCheckInterval(50 * time.Millisecond),
		WithMessageCheckInterval(100 * time.Millisecond),
		WithTimerCheckInterval(100 * time.Millisecond),
	}
	app, cleanup := createTestApp(t, append(base, opts...)...)
	t.Cleanup(cleanup)
	if register != nil {
		register(app)
	}
	require.NoError(t, app.Start(context.Background()))
	return app
}

func waitForScheduleDescription(t *testing.T, app *App, id string, predicate func(*ScheduleDescription) bool, timeout time.Duration) *ScheduleDescription {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		desc, err := DescribeSchedule(context.Background(), app, id)
		if err == nil && predicate(desc) {
			return desc
		}
		if err != nil {
			lastErr = err
		}
		time.Sleep(20 * time.Millisecond)
	}
	desc, err := DescribeSchedule(context.Background(), app, id)
	if err == nil {
		require.True(t, predicate(desc), "schedule %s did not reach the expected state: %+v", id, desc)
		return desc
	}
	if lastErr != nil {
		require.NoError(t, lastErr)
	}
	require.NoError(t, err)
	return nil
}

func scheduleInstanceCount(t *testing.T, app *App, workflowName string) int {
	t.Helper()
	result, err := app.Storage().ListInstances(context.Background(), storage.ListInstancesOptions{
		WorkflowNameFilter: workflowName,
		Limit:              100,
	})
	require.NoError(t, err)
	count := 0
	for _, inst := range result.Instances {
		if inst.WorkflowName == workflowName {
			count++
		}
	}
	return count
}

func TestScheduleValidation(t *testing.T) {
	app := startScheduleTestApp(t, nil)
	ctx := context.Background()
	valid := func() Schedule {
		return Schedule{ID: "valid", Workflow: "workflow", Every: 2 * time.Second}
	}

	tests := []struct {
		name   string
		mutate func(*Schedule)
	}{
		{"empty ID", func(s *Schedule) { s.ID = "" }},
		{"ID over 200 bytes", func(s *Schedule) { s.ID = strings.Repeat("x", 201) }},
		{"empty workflow", func(s *Schedule) { s.Workflow = "" }},
		{"unknown framework", func(s *Schedule) { s.Framework = "erlang" }},
		{"unknown overlap policy", func(s *Schedule) { s.Overlap = OverlapPolicy("overlap") }},
		{"neither cron nor every", func(s *Schedule) { s.Every = 0 }},
		{"both cron and every", func(s *Schedule) { s.Cron = "@hourly" }},
		{"invalid cron", func(s *Schedule) { s.Every = 0; s.Cron = "not a cron" }},
		{"invalid time zone", func(s *Schedule) { s.Every = 0; s.Cron = "@hourly"; s.TimeZone = "Mars/Olympus_Mons" }},
		{"time zone with every", func(s *Schedule) { s.TimeZone = "UTC" }},
		{"offset with cron", func(s *Schedule) { s.Every = 0; s.Cron = "@hourly"; s.Offset = time.Second }},
		{"every below one second", func(s *Schedule) { s.Every = 999 * time.Millisecond }},
		{"negative offset", func(s *Schedule) { s.Offset = -time.Second }},
		{"offset outside every", func(s *Schedule) { s.Offset = 2 * time.Second }},
		{"negative catch-up window", func(s *Schedule) { s.CatchupWindow = -time.Second }},
		{"catch-up window below ten seconds", func(s *Schedule) { s.CatchupWindow = 5 * time.Second }},
		{"input does not serialize", func(s *Schedule) { s.Input = func() {} }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := valid()
			tt.mutate(&s)
			require.ErrorIs(t, CreateSchedule(ctx, app, s), ErrInvalidArgument)
		})
	}

	// Update validates before it looks for the schedule.
	s := valid()
	s.ID = "missing"
	s.Every = time.Millisecond
	require.ErrorIs(t, UpdateSchedule(ctx, app, s), ErrInvalidArgument)
}

type scheduleTestInput struct {
	N int `json:"n"`
}

func TestEveryScheduleStartsRuns(t *testing.T) {
	const workflowName = "sched_every_echo"
	wf := DefineWorkflow(workflowName, func(ctx *WorkflowContext, input scheduleTestInput) (int, error) {
		return input.N, nil
	})
	app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()

	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID:       "every-basic",
		Workflow: workflowName,
		Input:    scheduleTestInput{N: 7},
		Every:    2 * time.Second,
	}))

	desc := waitForScheduleDescription(t, app, "every-basic", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) >= 1
	}, 8*time.Second)
	run := desc.Recent[0]
	require.False(t, run.Triggered)
	require.True(t, strings.HasPrefix(run.InstanceID, "every-basic-"), run.InstanceID)
	fireText := strings.TrimPrefix(run.InstanceID, "every-basic-")
	fireFromID, err := time.Parse(time.RFC3339Nano, fireText)
	require.NoError(t, err)
	require.True(t, fireFromID.Equal(run.FireTime.UTC()), "ID fire time %s, run fire time %s", fireFromID, run.FireTime)

	requireStatus(t, app, run.InstanceID, storage.StatusCompleted)
	result, err := GetWorkflowResult[int](ctx, app, run.InstanceID)
	require.NoError(t, err)
	require.Equal(t, 7, result.Output)

	require.NotEmpty(t, desc.NextFires)
	require.LessOrEqual(t, len(desc.NextFires), 5)
	for i := 1; i < len(desc.NextFires); i++ {
		require.True(t, desc.NextFires[i].After(desc.NextFires[i-1]), "NextFires is not ascending: %v", desc.NextFires)
	}
}

func blockingScheduleWorkflow(name, channel string) *WorkflowFunc[json.RawMessage, string] {
	return DefineWorkflow(name, func(ctx *WorkflowContext, _ json.RawMessage) (string, error) {
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, channel); err != nil {
			return "", err
		}
		return "released", nil
	})
}

func releaseScheduleRun(t *testing.T, app *App, instanceID, channel string) {
	t.Helper()
	require.NoError(t, SendToWorkflow(context.Background(), app, instanceID, channel, "release"))
}

func TestScheduleOverlapPolicies(t *testing.T) {
	t.Run("skip counts fires and starts nothing while a run blocks", func(t *testing.T) {
		const workflowName = "sched_overlap_skip_block"
		const channel = "sched-overlap-skip-release"
		wf := blockingScheduleWorkflow(workflowName, channel)
		app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
		ctx := context.Background()
		require.NoError(t, CreateSchedule(ctx, app, Schedule{
			ID: "overlap-skip", Workflow: workflowName, Every: 2 * time.Second, Overlap: OverlapSkip,
		}))

		first := waitForScheduleDescription(t, app, "overlap-skip", func(desc *ScheduleDescription) bool {
			return len(desc.Recent) >= 1
		}, 8*time.Second).Recent[0]
		desc := waitForScheduleDescription(t, app, "overlap-skip", func(desc *ScheduleDescription) bool {
			return desc.Skipped >= 1
		}, 8*time.Second)
		require.Len(t, desc.Recent, 1, "a second run started while the first was blocked")
		require.Equal(t, []string{first.InstanceID}, desc.Running)

		releaseScheduleRun(t, app, first.InstanceID, channel)
		requireStatus(t, app, first.InstanceID, storage.StatusCompleted)
	})

	t.Run("buffer one starts exactly one more run after the release", func(t *testing.T) {
		const workflowName = "sched_overlap_buffer_block"
		const channel = "sched-overlap-buffer-release"
		wf := blockingScheduleWorkflow(workflowName, channel)
		app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
		ctx := context.Background()
		require.NoError(t, CreateSchedule(ctx, app, Schedule{
			ID: "overlap-buffer", Workflow: workflowName, Every: 2 * time.Second, Overlap: OverlapBufferOne,
		}))

		first := waitForScheduleDescription(t, app, "overlap-buffer", func(desc *ScheduleDescription) bool {
			return len(desc.Recent) >= 1
		}, 8*time.Second).Recent[0]
		// The first fire during the block is buffered; the next one is skipped
		// because one is already buffered. Waiting for the skip proves both.
		desc := waitForScheduleDescription(t, app, "overlap-buffer", func(desc *ScheduleDescription) bool {
			return desc.Skipped >= 1
		}, 10*time.Second)
		require.Len(t, desc.Recent, 1)

		releaseScheduleRun(t, app, first.InstanceID, channel)
		requireStatus(t, app, first.InstanceID, storage.StatusCompleted)
		desc = waitForScheduleDescription(t, app, "overlap-buffer", func(desc *ScheduleDescription) bool {
			return len(desc.Recent) == 2
		}, 8*time.Second)
		require.Len(t, desc.Running, 1)
		require.NotEqual(t, first.InstanceID, desc.Recent[1].InstanceID)
		releaseScheduleRun(t, app, desc.Recent[1].InstanceID, channel)
	})

	t.Run("allow all starts a run at each fire", func(t *testing.T) {
		const workflowName = "sched_overlap_allow_block"
		const channel = "sched-overlap-allow-release"
		wf := blockingScheduleWorkflow(workflowName, channel)
		app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
		ctx := context.Background()
		require.NoError(t, CreateSchedule(ctx, app, Schedule{
			ID: "overlap-allow", Workflow: workflowName, Every: 2 * time.Second, Overlap: OverlapAllowAll,
		}))

		desc := waitForScheduleDescription(t, app, "overlap-allow", func(desc *ScheduleDescription) bool {
			return len(desc.Recent) >= 2
		}, 10*time.Second)
		require.GreaterOrEqual(t, len(desc.Running), 2)
		require.Zero(t, desc.Skipped)
		for _, id := range desc.Running {
			releaseScheduleRun(t, app, id, channel)
		}
	})
}

func TestSchedulePauseResumeAndTrigger(t *testing.T) {
	const workflowName = "sched_pause_echo"
	wf := DefineWorkflow(workflowName, func(ctx *WorkflowContext, input scheduleTestInput) (int, error) {
		return input.N, nil
	})
	app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()

	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID: "pause-resume", Workflow: workflowName, Input: scheduleTestInput{N: 1},
		Every: 2 * time.Second, Paused: true, Note: "created paused",
	}))
	desc, err := DescribeSchedule(ctx, app, "pause-resume")
	require.NoError(t, err)
	require.True(t, desc.Schedule.Paused)
	require.Equal(t, "created paused", desc.Schedule.Note)
	require.Empty(t, desc.NextFires)

	require.NoError(t, TriggerSchedule(ctx, app, "pause-resume"))
	desc = waitForScheduleDescription(t, app, "pause-resume", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) == 1
	}, 5*time.Second)
	require.True(t, desc.Recent[0].Triggered, "the trigger run is not marked as triggered")

	require.NoError(t, ResumeSchedule(ctx, app, "pause-resume", "running again"))
	waitForScheduleDescription(t, app, "pause-resume", func(desc *ScheduleDescription) bool {
		return !desc.Schedule.Paused && desc.Schedule.Note == "running again"
	}, 5*time.Second)
	desc = waitForScheduleDescription(t, app, "pause-resume", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) == 2
	}, 8*time.Second)
	require.False(t, desc.Recent[1].Triggered)
	require.Zero(t, desc.Missed, "fires during the pause were counted as missed")

	require.NoError(t, PauseSchedule(ctx, app, "pause-resume", "stop here"))
	desc = waitForScheduleDescription(t, app, "pause-resume", func(desc *ScheduleDescription) bool {
		return desc.Schedule.Paused && desc.Schedule.Note == "stop here"
	}, 5*time.Second)
	count := len(desc.Recent)
	time.Sleep(2300 * time.Millisecond)
	desc, err = DescribeSchedule(ctx, app, "pause-resume")
	require.NoError(t, err)
	require.Len(t, desc.Recent, count, "a paused schedule started a run")
}

func TestUpdateScheduleChangesInputOfLaterRuns(t *testing.T) {
	const workflowName = "sched_update_echo"
	wf := DefineWorkflow(workflowName, func(ctx *WorkflowContext, input scheduleTestInput) (int, error) {
		return input.N, nil
	})
	app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()

	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID: "update-input", Workflow: workflowName, Input: scheduleTestInput{N: 1}, Every: 2 * time.Second,
	}))
	waitForScheduleDescription(t, app, "update-input", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) >= 1
	}, 8*time.Second)

	require.NoError(t, UpdateSchedule(ctx, app, Schedule{
		ID: "update-input", Workflow: workflowName, Input: scheduleTestInput{N: 2}, Every: 2 * time.Second,
	}))
	desc := waitForScheduleDescription(t, app, "update-input", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) >= 2
	}, 8*time.Second)
	latest := desc.Recent[len(desc.Recent)-1]
	inst, err := app.Storage().GetInstance(ctx, latest.InstanceID)
	require.NoError(t, err)
	var input scheduleTestInput
	require.NoError(t, json.Unmarshal(inst.InputData, &input))
	require.Equal(t, 2, input.N)
}

func TestScheduleCatchupAfterRestart(t *testing.T) {
	const workflowName = "sched_catchup_block"
	const channel = "sched-catchup-release"
	wf := blockingScheduleWorkflow(workflowName, channel)
	app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID: "catchup", Workflow: workflowName, Every: time.Second,
	}))
	databasePath := app.config.databaseURL
	require.NoError(t, app.Shutdown(ctx))

	time.Sleep(4 * time.Second)

	app2 := NewApp(
		WithDatabase(databasePath), WithAutoMigrate(false),
		WithWorkflowResumptionInterval(20*time.Millisecond),
		WithRecurCheckInterval(50*time.Millisecond),
		WithMessageCheckInterval(100*time.Millisecond),
		WithTimerCheckInterval(100*time.Millisecond),
	)
	t.Cleanup(func() { _ = app2.Shutdown(context.Background()) })
	RegisterWorkflow(app2, wf)
	require.NoError(t, app2.Start(ctx))

	desc := waitForScheduleDescription(t, app2, "catchup", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) >= 1
	}, 8*time.Second)
	require.Len(t, desc.Recent, 1, "the missed fires collapsed into exactly one run")
	require.GreaterOrEqual(t, desc.Missed, int64(2), "the other missed fires were not counted")
	require.Len(t, desc.Running, 1)
}

func TestDeleteScheduleAndCreateAgain(t *testing.T) {
	const workflowName = "sched_delete_block"
	const channel = "sched-delete-release"
	wf := blockingScheduleWorkflow(workflowName, channel)
	app := startScheduleTestApp(t, func(app *App) { RegisterWorkflow(app, wf) })
	ctx := context.Background()
	s := Schedule{
		ID: "delete-me", Workflow: workflowName, Every: 2 * time.Second, Overlap: OverlapAllowAll,
	}
	require.NoError(t, CreateSchedule(ctx, app, s))
	desc := waitForScheduleDescription(t, app, s.ID, func(desc *ScheduleDescription) bool {
		return len(desc.Recent) >= 1
	}, 8*time.Second)
	blockedRun := desc.Recent[0].InstanceID
	// Recent lists a run as soon as the schedule creates it, before the run
	// reaches its Receive.
	requireStatus(t, app, blockedRun, storage.StatusWaitingForMessage)

	require.ErrorIs(t, CreateSchedule(ctx, app, s), ErrScheduleExists)
	require.NoError(t, DeleteSchedule(ctx, app, s.ID))
	_, err := DescribeSchedule(ctx, app, s.ID)
	require.ErrorIs(t, err, ErrScheduleNotFound)

	inst, err := app.Storage().GetInstance(ctx, blockedRun)
	require.NoError(t, err)
	require.Equal(t, storage.StatusWaitingForMessage, inst.Status, "the run the schedule started did not keep running")
	before := scheduleInstanceCount(t, app, workflowName)
	time.Sleep(2300 * time.Millisecond)
	require.Equal(t, before, scheduleInstanceCount(t, app, workflowName), "a deleted schedule started another run")

	releaseScheduleRun(t, app, blockedRun, channel)
	requireStatus(t, app, blockedRun, storage.StatusCompleted)

	recreated := s
	recreated.Paused = true
	require.NoError(t, CreateSchedule(ctx, app, recreated))
	_, err = DescribeSchedule(ctx, app, s.ID)
	require.NoError(t, err)
}

func TestListSchedules(t *testing.T) {
	app := startScheduleTestApp(t, nil)
	ctx := context.Background()
	for _, id := range []string{"list-b", "list-a"} {
		require.NoError(t, CreateSchedule(ctx, app, Schedule{
			ID: id, Workflow: "unused", Every: 2 * time.Second, Paused: true,
		}))
	}

	list, err := ListSchedules(ctx, app)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "list-a", list[0].Schedule.ID)
	require.Equal(t, "list-b", list[1].Schedule.ID)

	require.NoError(t, DeleteSchedule(ctx, app, "list-a"))
	list, err = ListSchedules(ctx, app)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "list-b", list[0].Schedule.ID)
}

func TestScheduleFunctionsRequireRunningApp(t *testing.T) {
	ctx := context.Background()
	valid := Schedule{ID: "x", Workflow: "w", Every: 2 * time.Second}
	calls := func(app *App) map[string]func() error {
		return map[string]func() error{
			"create":  func() error { return CreateSchedule(ctx, app, valid) },
			"update":  func() error { return UpdateSchedule(ctx, app, valid) },
			"pause":   func() error { return PauseSchedule(ctx, app, "x", "") },
			"resume":  func() error { return ResumeSchedule(ctx, app, "x", "") },
			"trigger": func() error { return TriggerSchedule(ctx, app, "x") },
			"delete":  func() error { return DeleteSchedule(ctx, app, "x") },
			"describe": func() error {
				_, err := DescribeSchedule(ctx, app, "x")
				return err
			},
			"list": func() error {
				_, err := ListSchedules(ctx, app)
				return err
			},
		}
	}

	t.Run("before start", func(t *testing.T) {
		app := NewApp(WithDatabase(t.TempDir()+"/never-opened.db"), WithAutoMigrate(false))
		for name, call := range calls(app) {
			require.ErrorIs(t, call(), ErrAppNotRunning, name)
		}
	})

	t.Run("after shutdown", func(t *testing.T) {
		app := startScheduleTestApp(t, nil)
		require.NoError(t, app.Shutdown(ctx))
		for name, call := range calls(app) {
			require.ErrorIs(t, call(), ErrAppNotRunning, name)
		}
	})
}

func TestScheduleRunDuplicateIDCountsAsSkipped(t *testing.T) {
	app := startScheduleTestApp(t, nil)
	ctx := context.Background()

	// A stopped worker can have created the deterministic run row without the
	// schedule having recorded the run. Pre-create the next few fire rows;
	// whichever fire the schedule handles first must become a recorded skip,
	// not a storage error that aborts the schedule.
	def := testScheduleDefinition("duplicate-fire")
	def.Every = 2 * time.Second
	cursor := time.Now().UTC()
	for range 5 {
		fire, ok, err := firstScheduleFireAfter(def, cursor)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, app.Storage().CreateInstance(ctx, &storage.WorkflowInstance{
			InstanceID:   scheduleRunInstanceID(def.ID, fire),
			WorkflowName: "unused",
			Framework:    FrameworkGo,
			Status:       storage.StatusCompleted,
			InputData:    json.RawMessage("null"),
			StartedAt:    fire,
			UpdatedAt:    fire,
		}))
		cursor = fire
	}

	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID: def.ID, Workflow: "unused", Every: def.Every,
	}))
	desc := waitForScheduleDescription(t, app, def.ID, func(desc *ScheduleDescription) bool {
		return desc.Skipped >= 1
	}, 8*time.Second)
	require.Empty(t, desc.Recent, "the duplicate fire started a second run")
}

func TestScheduleRunOfAnotherFramework(t *testing.T) {
	app := startScheduleTestApp(t, nil)
	ctx := context.Background()
	require.NoError(t, CreateSchedule(ctx, app, Schedule{
		ID: "python-schedule", Workflow: "edda_workflow", Framework: FrameworkPython,
		Every: 2 * time.Second, Paused: true,
	}))
	require.NoError(t, TriggerSchedule(ctx, app, "python-schedule"))
	desc := waitForScheduleDescription(t, app, "python-schedule", func(desc *ScheduleDescription) bool {
		return len(desc.Recent) == 1
	}, 5*time.Second)

	inst, err := app.Storage().GetInstance(ctx, desc.Recent[0].InstanceID)
	require.NoError(t, err)
	require.Equal(t, FrameworkPython, inst.Framework)
	require.JSONEq(t, `{}`, string(inst.InputData))
	require.Empty(t, inst.SourceHash)
}

func TestScheduleNotFound(t *testing.T) {
	app := startScheduleTestApp(t, nil)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"pause":   func() error { return PauseSchedule(ctx, app, "missing", "") },
		"resume":  func() error { return ResumeSchedule(ctx, app, "missing", "") },
		"trigger": func() error { return TriggerSchedule(ctx, app, "missing") },
		"delete":  func() error { return DeleteSchedule(ctx, app, "missing") },
		"describe": func() error {
			_, err := DescribeSchedule(ctx, app, "missing")
			return err
		},
	} {
		require.ErrorIs(t, call(), ErrScheduleNotFound, name)
	}
}
