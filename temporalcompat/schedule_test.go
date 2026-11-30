package temporalcompat_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/temporalcompat"
)

// The workflows the schedules start.

func schedEcho(_ workflow.Context, s string) (string, error) { return s, nil }

// schedBlock runs until it gets the signal "release" or is cancelled.
func schedBlock(ctx workflow.Context) error {
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(workflow.GetSignalChannel(ctx, "release"), func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
	sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
	sel.Select(ctx)
	return ctx.Err()
}

func schedFail(workflow.Context) error {
	return temporal.NewNonRetryableApplicationError("boom", "Boom", nil)
}

// schedCount returns one more than the result of the schedule's last run.
func schedCount(ctx workflow.Context) (int, error) {
	n := 0
	if workflow.HasLastCompletionResult(ctx) {
		if err := workflow.GetLastCompletionResult(ctx, &n); err != nil {
			return 0, err
		}
	}
	return n + 1, nil
}

// schedLastError fails, unless the schedule hands it the failure of its
// last run, which it returns.
func schedLastError(ctx workflow.Context) (string, error) {
	if err := workflow.GetLastError(ctx); err != nil {
		return "last error: " + err.Error(), nil
	}
	return "", temporal.NewNonRetryableApplicationError("first failure", "First", nil)
}

func registerScheduleWorkflows(r worker.Registry) {
	registerWorkflow(r, "sched-echo", schedEcho)
	registerWorkflow(r, "sched-block", schedBlock)
	registerWorkflow(r, "sched-fail", schedFail)
	registerWorkflow(r, "sched-count", schedCount)
	registerWorkflow(r, "sched-last-error", schedLastError)
}

func newScheduleEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, registerScheduleWorkflows)
}

func schedAction(id, wf string, args ...any) *client.ScheduleWorkflowAction {
	return &client.ScheduleWorkflowAction{ID: id, Workflow: wf, Args: args, TaskQueue: testTaskQueue}
}

func everySecond() client.ScheduleSpec {
	return client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Second}}}
}

// hourlyFromTomorrow has no action time within a day: its schedule acts
// only when triggered or backfilled.
func hourlyFromTomorrow() client.ScheduleSpec {
	return client.ScheduleSpec{
		Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}},
		StartAt:   time.Now().Add(24 * time.Hour),
	}
}

func createSchedule(t *testing.T, c client.Client, opts client.ScheduleOptions) client.ScheduleHandle {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	h, err := c.ScheduleClient().Create(ctx, opts)
	if err != nil {
		t.Fatalf("create schedule %q: %v", opts.ID, err)
	}
	return h
}

func describeSchedule(t *testing.T, h client.ScheduleHandle) *client.ScheduleDescription {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	d, err := h.Describe(ctx)
	if err != nil {
		t.Fatalf("describe schedule %q: %v", h.GetID(), err)
	}
	return d
}

// waitForSchedule waits until the schedule's description satisfies ok and
// returns it.
func waitForSchedule(t *testing.T, h client.ScheduleHandle, what string, ok func(*client.ScheduleDescription) bool) *client.ScheduleDescription {
	t.Helper()
	var d *client.ScheduleDescription
	waitForCondition(t, fmt.Sprintf("schedule %q: %s", h.GetID(), what), 30*time.Second, func() (bool, error) {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		var err error
		d, err = h.Describe(ctx)
		if err != nil {
			return false, err
		}
		return ok(d), nil
	})
	return d
}

func waitForActions(t *testing.T, h client.ScheduleHandle, n int) *client.ScheduleDescription {
	t.Helper()
	return waitForSchedule(t, h, fmt.Sprintf("%d actions", n), func(d *client.ScheduleDescription) bool { return d.Info.NumActions >= n })
}

// waitForIdle waits until the schedule has taken n actions and saw the
// runs it tracks end.
func waitForIdle(t *testing.T, h client.ScheduleHandle, n int) *client.ScheduleDescription {
	t.Helper()
	return waitForSchedule(t, h, fmt.Sprintf("%d actions, none running", n), func(d *client.ScheduleDescription) bool {
		return d.Info.NumActions == n && len(d.Info.RunningWorkflows) == 0
	})
}

func triggerSchedule(t *testing.T, h client.ScheduleHandle, overlap enumspb.ScheduleOverlapPolicy) {
	t.Helper()
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	if err := h.Trigger(ctx, client.ScheduleTriggerOptions{Overlap: overlap}); err != nil {
		t.Fatalf("trigger schedule %q: %v", h.GetID(), err)
	}
}

func actionResult(t *testing.T, c client.Client, a client.ScheduleActionResult, out any) error {
	t.Helper()
	if a.StartWorkflowResult == nil {
		t.Fatalf("an action has no workflow: %+v", a)
	}
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()
	return c.GetWorkflow(ctx, a.StartWorkflowResult.WorkflowID, a.StartWorkflowResult.FirstExecutionRunID).Get(ctx, out)
}

func isNotFound(err error) bool {
	var nf *serviceerror.NotFound
	return errors.As(err, &nf)
}

func isInvalidArgument(err error) bool {
	var ia *serviceerror.InvalidArgument
	return errors.As(err, &ia)
}

func decodePayload(t *testing.T, p *commonpb.Payload, out any) {
	t.Helper()
	if err := converter.GetDefaultDataConverter().FromPayload(p, out); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
}

// TestScheduleRunsAtActionTimes: a schedule starts its workflow at each
// action time, under the action's workflow ID and the nominal time, with
// the action's memo and the schedule's search attributes; a deleted
// schedule starts nothing more.
func TestScheduleRunsAtActionTimes(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()

	action := schedAction("echo", "sched-echo", "hello")
	action.Memo = map[string]any{"from": "schedule"}
	h := createSchedule(t, e.client, client.ScheduleOptions{ID: "every-second", Spec: everySecond(), Action: action})

	d := waitForActions(t, h, 2)
	if n := len(d.Info.NextActionTimes); n != 10 {
		t.Fatalf("next action times: got %d, want 10", n)
	}
	var prev time.Time
	for _, a := range d.Info.RecentActions {
		if a.ScheduleTime.Nanosecond() != 0 || !a.ScheduleTime.After(prev) {
			t.Fatalf("schedule times are not whole, increasing seconds: %v", d.Info.RecentActions)
		}
		prev = a.ScheduleTime
		if a.ActualTime.Before(a.ScheduleTime) {
			t.Fatalf("an action ran at %v, before its time %v", a.ActualTime, a.ScheduleTime)
		}
		if want := "echo-" + a.ScheduleTime.UTC().Format(time.RFC3339); a.StartWorkflowResult.WorkflowID != want {
			t.Fatalf("workflow ID: got %q, want %q", a.StartWorkflowResult.WorkflowID, want)
		}
		var out string
		if err := actionResult(t, e.client, a, &out); err != nil || out != "hello" {
			t.Fatalf("run result: %q, %v", out, err)
		}
	}

	first := d.Info.RecentActions[0]
	desc := describeWorkflow(t, e.client, first.StartWorkflowResult.WorkflowID, first.StartWorkflowResult.FirstExecutionRunID)
	by, ok := desc.TypedSearchAttributes.GetKeyword(temporal.NewSearchAttributeKeyKeyword("TemporalScheduledById"))
	if !ok || by != "every-second" {
		t.Fatalf("TemporalScheduledById: %q, %v", by, ok)
	}
	at, ok := desc.TypedSearchAttributes.GetTime(temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime"))
	if !ok || !at.Equal(first.ScheduleTime) {
		t.Fatalf("TemporalScheduledStartTime: %v, %v; want %v", at, ok, first.ScheduleTime)
	}
	var from string
	decodePayload(t, desc.Memo.GetFields()["from"], &from)
	if from != "schedule" {
		t.Fatalf("memo: %q", from)
	}

	count := func() int {
		t.Helper()
		resp, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: "TemporalScheduledById = 'every-second'"})
		if err != nil {
			t.Fatal(err)
		}
		return len(resp.GetExecutions())
	}
	if n := count(); n < 2 {
		t.Fatalf("runs listed by the schedule's ID: %d", n)
	}
	if err := h.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Describe(ctx); !isNotFound(err) {
		t.Fatalf("describe after delete: %v", err)
	}
	n := count()
	time.Sleep(2500 * time.Millisecond)
	if m := count(); m != n {
		t.Fatalf("a deleted schedule started %d more runs", m-n)
	}
}

// TestScheduleTriggerPauseBackfill: a trigger and a backfill start the
// workflow while the schedule is paused, and pause and unpause set the
// schedule's note.
func TestScheduleTriggerPauseBackfill(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()

	h := createSchedule(t, e.client, client.ScheduleOptions{
		ID:     "manual",
		Spec:   client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}}},
		Action: schedAction("manual-echo", "sched-echo", "x"),
		Paused: true, Note: "created paused",
	})
	d := describeSchedule(t, h)
	if !d.Schedule.State.Paused || d.Schedule.State.Note != "created paused" || d.Info.NumActions != 0 {
		t.Fatalf("new schedule: %+v, %d actions", d.Schedule.State, d.Info.NumActions)
	}

	triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	waitForIdle(t, h, 1)

	if err := h.Unpause(ctx, client.ScheduleUnpauseOptions{Note: "resumed"}); err != nil {
		t.Fatal(err)
	}
	if s := describeSchedule(t, h).Schedule.State; s.Paused || s.Note != "resumed" {
		t.Fatalf("after unpause: %+v", s)
	}
	if err := h.Pause(ctx, client.SchedulePauseOptions{Note: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if s := describeSchedule(t, h).Schedule.State; !s.Paused || s.Note != "stopped" {
		t.Fatalf("after pause: %+v", s)
	}

	h0 := time.Now().UTC().Truncate(time.Hour)
	if err := h.Backfill(ctx, client.ScheduleBackfillOptions{Backfill: []client.ScheduleBackfill{{
		Start: h0.Add(-3 * time.Hour), End: h0.Add(-time.Hour), Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
	}}}); err != nil {
		t.Fatal(err)
	}
	d = waitForActions(t, h, 4)
	got := make([]time.Time, 0, len(d.Info.RecentActions)-1)
	for _, a := range d.Info.RecentActions[1:] {
		got = append(got, a.ScheduleTime.UTC())
	}
	want := []time.Time{h0.Add(-3 * time.Hour), h0.Add(-2 * time.Hour), h0.Add(-time.Hour)}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("backfilled times: got %v, want %v", got, want)
	}
	if !d.Schedule.State.Paused {
		t.Fatal("a backfill unpaused the schedule")
	}
	for _, a := range d.Info.RecentActions {
		var out string
		if err := actionResult(t, e.client, a, &out); err != nil || out != "x" {
			t.Fatalf("run result: %q, %v", out, err)
		}
	}
}

// TestScheduleInitialPatch: a create can trigger the schedule and backfill
// it at once.
func TestScheduleInitialPatch(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	h0 := time.Now().UTC().Truncate(time.Hour)
	h := createSchedule(t, e.client, client.ScheduleOptions{
		ID: "initial", Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}}},
		Action: schedAction("initial-echo", "sched-echo", "y"), Paused: true, TriggerImmediately: true,
		ScheduleBackfill: []client.ScheduleBackfill{{Start: h0.Add(-2 * time.Hour), End: h0.Add(-2 * time.Hour), Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL}},
	})
	d := waitForActions(t, h, 2)
	if n := d.Info.NumActions; n != 2 {
		t.Fatalf("actions: %d", n)
	}
	times := []time.Time{d.Info.RecentActions[0].ScheduleTime, d.Info.RecentActions[1].ScheduleTime}
	if !slices.ContainsFunc(times, h0.Add(-2*time.Hour).Equal) {
		t.Fatalf("the backfilled time is not among %v", times)
	}
}

// TestScheduleUpdate: an update replaces the schedule, its action included;
// an invalid one changes nothing.
func TestScheduleUpdate(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()

	key := temporal.NewSearchAttributeKeyKeyword("CustomKeywordField")
	h := createSchedule(t, e.client, client.ScheduleOptions{
		ID: "update", Spec: hourlyFromTomorrow(), Action: schedAction("update-echo", "sched-echo", "before"), Note: "v1",
		TypedSearchAttributes: temporal.NewSearchAttributes(key.ValueSet("one")),
	})
	before := describeSchedule(t, h)
	err := h.Update(ctx, client.ScheduleUpdateOptions{DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
		s := in.Description.Schedule
		s.Action.(*client.ScheduleWorkflowAction).Args = []any{"after"}
		s.Spec.Intervals = []client.ScheduleIntervalSpec{{Every: 2 * time.Hour}}
		s.State.Note = "v2"
		sa := temporal.NewSearchAttributes(key.ValueSet("two"))
		return &client.ScheduleUpdate{Schedule: &s, TypedSearchAttributes: &sa}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	after := describeSchedule(t, h)
	if after.Schedule.State.Note != "v2" {
		t.Fatalf("note: %q", after.Schedule.State.Note)
	}
	if iv := after.Schedule.Spec.Intervals; len(iv) != 1 || iv[0].Every != 2*time.Hour {
		t.Fatalf("intervals: %+v", iv)
	}
	if after.Info.LastUpdateAt.Before(before.Info.CreatedAt) {
		t.Fatalf("last update %v is before the create %v", after.Info.LastUpdateAt, before.Info.CreatedAt)
	}
	if v, _ := after.TypedSearchAttributes.GetKeyword(key); v != "two" {
		t.Fatalf("search attribute after the update: %q", v)
	}

	triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	d := waitForIdle(t, h, 1)
	var out string
	if err := actionResult(t, e.client, d.Info.RecentActions[0], &out); err != nil || out != "after" {
		t.Fatalf("run result: %q, %v", out, err)
	}

	err = h.Update(ctx, client.ScheduleUpdateOptions{DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
		s := in.Description.Schedule
		s.Spec.CronExpressions = []string{"not a cron"}
		s.State.Note = "v3"
		return &client.ScheduleUpdate{Schedule: &s}, nil
	}})
	if !isInvalidArgument(err) {
		t.Fatalf("an invalid update: %v", err)
	}
	if note := describeSchedule(t, h).Schedule.State.Note; note != "v2" {
		t.Fatalf("an invalid update changed the note to %q", note)
	}
}

// TestScheduleList: a list filters schedules by their search attributes,
// TemporalSchedulePaused and ScheduleId, newest first, a page at a time.
func TestScheduleList(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()

	key := temporal.NewSearchAttributeKeyKeyword("CustomKeywordField")
	for i, id := range []string{"list-a", "list-b", "list-c"} {
		parity := "even"
		if i%2 == 1 {
			parity = "odd"
		}
		createSchedule(t, e.client, client.ScheduleOptions{
			ID: id, Spec: hourlyFromTomorrow(), Action: schedAction(id+"-wf", "sched-echo", id),
			Paused: id != "list-b", Note: "note " + id, Memo: map[string]any{"index": i},
			TypedSearchAttributes: temporal.NewSearchAttributes(key.ValueSet(parity)),
		})
	}
	list := func(query string, pageSize int) []*client.ScheduleListEntry {
		t.Helper()
		iter, err := e.client.ScheduleClient().List(ctx, client.ScheduleListOptions{PageSize: pageSize, Query: query})
		if err != nil {
			t.Fatal(err)
		}
		var out []*client.ScheduleListEntry
		for iter.HasNext() {
			s, err := iter.Next()
			if err != nil {
				t.Fatalf("list %q: %v", query, err)
			}
			out = append(out, s)
		}
		return out
	}
	ids := func(entries []*client.ScheduleListEntry) []string {
		out := make([]string, 0, len(entries))
		for _, s := range entries {
			out = append(out, s.ID)
		}
		return out
	}
	for _, c := range []struct {
		query string
		want  []string
	}{
		{"", []string{"list-c", "list-b", "list-a"}},
		{"TemporalSchedulePaused = true", []string{"list-c", "list-a"}},
		{"CustomKeywordField = 'odd'", []string{"list-b"}},
		{"ScheduleId = 'list-a'", []string{"list-a"}},
	} {
		if got := ids(list(c.query, 1)); !slices.Equal(got, c.want) {
			t.Fatalf("list %q: got %v, want %v", c.query, got, c.want)
		}
	}

	b := list("ScheduleId = 'list-b'", 0)[0]
	if b.Paused || b.Note != "note list-b" || b.WorkflowType.Name != "sched-echo" || len(b.NextActionTimes) != 5 {
		t.Fatalf("entry: %+v", b)
	}
	if b.Spec == nil || len(b.Spec.Intervals) != 1 || b.Spec.Intervals[0].Every != time.Hour {
		t.Fatalf("entry spec: %+v", b.Spec)
	}
	var index int
	decodePayload(t, b.Memo.GetFields()["index"], &index)
	if index != 1 {
		t.Fatalf("entry memo: %d", index)
	}

	svc := e.client.WorkflowService()
	for query, want := range map[string]int64{"": 3, "TemporalSchedulePaused = true": 2} {
		resp, err := svc.CountSchedules(ctx, &workflowservice.CountSchedulesRequest{Namespace: temporalcompat.Namespace, Query: query})
		if err != nil || resp.GetCount() != want {
			t.Fatalf("count %q: %v, %v; want %d", query, resp.GetCount(), err, want)
		}
	}
	if _, err := svc.ListSchedules(ctx, &workflowservice.ListSchedulesRequest{Namespace: temporalcompat.Namespace, Query: "NoSuchAttribute = 1"}); !isInvalidArgument(err) {
		t.Fatalf("a query on an unknown attribute: %v", err)
	}
}

// TestScheduleOverlapPolicies: the overlap policies with a run that is still
// running.
func TestScheduleOverlapPolicies(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	// The subtests run after this function returns, and may wait for a
	// parallel slot long after it: each takes its own deadline when it runs.
	subCtx := func(t *testing.T) context.Context {
		ctx, cancel := rpcCtx(2 * time.Minute)
		t.Cleanup(cancel)
		return ctx
	}

	// first creates a schedule and triggers its first run.
	first := func(t *testing.T, id string, policy enumspb.ScheduleOverlapPolicy) (client.ScheduleHandle, client.ScheduleWorkflowExecution) {
		t.Helper()
		h := createSchedule(t, e.client, client.ScheduleOptions{ID: id, Spec: hourlyFromTomorrow(), Overlap: policy, Action: schedAction(id+"-wf", "sched-block")})
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForSchedule(t, h, "a running workflow", func(d *client.ScheduleDescription) bool { return len(d.Info.RunningWorkflows) == 1 })
		return h, d.Info.RunningWorkflows[0]
	}
	status := func(t *testing.T, ctx context.Context, ex client.ScheduleWorkflowExecution, want enumspb.WorkflowExecutionStatus) {
		t.Helper()
		waitForCondition(t, fmt.Sprintf("%s is %s", ex.WorkflowID, want), 20*time.Second, func() (bool, error) {
			d, err := e.client.DescribeWorkflow(ctx, ex.WorkflowID, ex.FirstExecutionRunID)
			if err != nil {
				return false, err
			}
			return d.Status == want, nil
		})
	}

	t.Run("skip", func(t *testing.T) {
		t.Parallel()
		h, _ := first(t, "skip", enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForSchedule(t, h, "a skipped start", func(d *client.ScheduleDescription) bool { return d.Info.NumActionsSkippedOverlap == 1 })
		if d.Info.NumActions != 1 {
			t.Fatalf("actions: %d", d.Info.NumActions)
		}
	})

	t.Run("buffer one", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h, run := first(t, "buffer-one", enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForSchedule(t, h, "a skipped start", func(d *client.ScheduleDescription) bool { return d.Info.NumActionsSkippedOverlap == 1 })
		if d.Info.NumActions != 1 {
			t.Fatalf("actions before the release: %d", d.Info.NumActions)
		}
		if err := e.client.SignalWorkflow(ctx, run.WorkflowID, run.FirstExecutionRunID, "release", nil); err != nil {
			t.Fatal(err)
		}
		d = waitForSchedule(t, h, "the buffered start", func(d *client.ScheduleDescription) bool {
			return d.Info.NumActions == 2 && len(d.Info.RunningWorkflows) == 1
		})
		if d.Info.RunningWorkflows[0].FirstExecutionRunID == run.FirstExecutionRunID {
			t.Fatal("the first run is still tracked")
		}
		if d.Info.NumActionsSkippedOverlap != 1 {
			t.Fatalf("skipped: %d", d.Info.NumActionsSkippedOverlap)
		}
		status(t, ctx, run, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
	})

	t.Run("buffer all", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h, run := first(t, "buffer-all", enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		for n := 2; n <= 3; n++ {
			if err := e.client.SignalWorkflow(ctx, run.WorkflowID, run.FirstExecutionRunID, "release", nil); err != nil {
				t.Fatal(err)
			}
			d := waitForSchedule(t, h, fmt.Sprintf("buffered start %d", n), func(d *client.ScheduleDescription) bool {
				return d.Info.NumActions == n && len(d.Info.RunningWorkflows) == 1
			})
			run = d.Info.RunningWorkflows[0]
		}
		if d := describeSchedule(t, h); d.Info.NumActionsSkippedOverlap != 0 {
			t.Fatalf("skipped: %d", d.Info.NumActionsSkippedOverlap)
		}
	})

	t.Run("cancel other", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h, run := first(t, "cancel-other", enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForSchedule(t, h, "the second run", func(d *client.ScheduleDescription) bool {
			return d.Info.NumActions == 2 && len(d.Info.RunningWorkflows) == 1
		})
		if d.Info.RunningWorkflows[0].FirstExecutionRunID == run.FirstExecutionRunID {
			t.Fatal("the cancelled run is still tracked")
		}
		status(t, ctx, run, enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED)
	})

	t.Run("terminate other", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h, run := first(t, "terminate-other", enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER)
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForSchedule(t, h, "the second run", func(d *client.ScheduleDescription) bool {
			return d.Info.NumActions == 2 && len(d.Info.RunningWorkflows) == 1
		})
		if d.Info.RunningWorkflows[0].FirstExecutionRunID == run.FirstExecutionRunID {
			t.Fatal("the terminated run is still tracked")
		}
		status(t, ctx, run, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	})

	t.Run("allow all", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h := createSchedule(t, e.client, client.ScheduleOptions{
			ID: "allow-all", Spec: hourlyFromTomorrow(), Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
			Action: schedAction("allow-all-wf", "sched-block"),
		})
		for n := 1; n <= 2; n++ {
			// Runs started in one second would share a workflow ID.
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 50*time.Millisecond)))
			triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
			waitForActions(t, h, n)
		}
		d := describeSchedule(t, h)
		if len(d.Info.RunningWorkflows) != 0 {
			t.Fatalf("an ALLOW_ALL schedule tracks %v", d.Info.RunningWorkflows)
		}
		for _, a := range d.Info.RecentActions {
			status(t, ctx, *a.StartWorkflowResult, enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
		}
	})
}

// TestSchedulePauseOnFailure: a failed run pauses a schedule with
// PauseOnFailure, with the server's note.
func TestSchedulePauseOnFailure(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	h := createSchedule(t, e.client, client.ScheduleOptions{
		ID: "pause-on-failure", Spec: hourlyFromTomorrow(), PauseOnFailure: true, Action: schedAction("failing", "sched-fail"),
	})
	triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	d := waitForSchedule(t, h, "paused", func(d *client.ScheduleDescription) bool { return d.Schedule.State.Paused })
	run := d.Info.RecentActions[0].StartWorkflowResult
	if want := fmt.Sprintf("paused due to workflow failure: %s: boom", run.WorkflowID); d.Schedule.State.Note != want {
		t.Fatalf("note: got %q, want %q", d.Schedule.State.Note, want)
	}
	if len(d.Info.RunningWorkflows) != 0 {
		t.Fatalf("running: %v", d.Info.RunningWorkflows)
	}
}

// TestScheduleCompletionState: each run gets the result of the last run
// that completed, and the failure of the run before it when that failed.
func TestScheduleCompletionState(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)

	t.Run("last completion result", func(t *testing.T) {
		t.Parallel()
		h := createSchedule(t, e.client, client.ScheduleOptions{ID: "completion", Spec: hourlyFromTomorrow(), Action: schedAction("count", "sched-count")})
		for want := 1; want <= 3; want++ {
			triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
			d := waitForIdle(t, h, want)
			var n int
			if err := actionResult(t, e.client, d.Info.RecentActions[want-1], &n); err != nil || n != want {
				t.Fatalf("run %d: got %d, %v", want, n, err)
			}
		}
	})

	t.Run("continued failure", func(t *testing.T) {
		t.Parallel()
		h := createSchedule(t, e.client, client.ScheduleOptions{ID: "last-error", Spec: hourlyFromTomorrow(), Action: schedAction("last-error", "sched-last-error")})
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d := waitForIdle(t, h, 1)
		var out string
		if err := actionResult(t, e.client, d.Info.RecentActions[0], &out); err == nil {
			t.Fatalf("the first run did not fail: %q", out)
		}
		triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
		d = waitForIdle(t, h, 2)
		if err := actionResult(t, e.client, d.Info.RecentActions[1], &out); err != nil || !strings.HasPrefix(out, "last error: first failure") {
			t.Fatalf("the second run: %q, %v", out, err)
		}
	})
}

// TestScheduleRemainingActions: a schedule with limited actions stops after
// them; a trigger still starts the workflow and uses none.
func TestScheduleRemainingActions(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	h := createSchedule(t, e.client, client.ScheduleOptions{
		ID: "limited", Spec: everySecond(), RemainingActions: 2, Action: schedAction("limited-wf", "sched-echo", "z"),
	})
	d := waitForActions(t, h, 2)
	if s := d.Schedule.State; !s.LimitedActions || s.RemainingActions != 0 {
		t.Fatalf("state: %+v", s)
	}
	if len(d.Info.NextActionTimes) != 0 {
		t.Fatalf("next action times: %v", d.Info.NextActionTimes)
	}
	time.Sleep(2 * time.Second)
	if n := describeSchedule(t, h).Info.NumActions; n != 2 {
		t.Fatalf("actions after the limit: %d", n)
	}
	triggerSchedule(t, h, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	d = waitForActions(t, h, 3)
	if s := d.Schedule.State; s.RemainingActions != 0 {
		t.Fatalf("a trigger used an action: %+v", s)
	}
}

// TestScheduleErrors: the errors of the schedule RPCs.
func TestScheduleErrors(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()

	opts := client.ScheduleOptions{ID: "dup", Spec: hourlyFromTomorrow(), Action: schedAction("dup-wf", "sched-echo", "x")}
	createSchedule(t, e.client, opts)
	if _, err := e.client.ScheduleClient().Create(ctx, opts); !errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
		t.Fatalf("a second create: %v", err)
	}

	missing := e.client.ScheduleClient().GetHandle(ctx, "missing")
	if _, err := missing.Describe(ctx); !isNotFound(err) {
		t.Fatalf("describe: %v", err)
	}
	if err := missing.Trigger(ctx, client.ScheduleTriggerOptions{}); !isNotFound(err) {
		t.Fatalf("trigger: %v", err)
	}
	if err := missing.Pause(ctx, client.SchedulePauseOptions{}); !isNotFound(err) {
		t.Fatalf("pause: %v", err)
	}
	if err := missing.Delete(ctx); !isNotFound(err) {
		t.Fatalf("delete: %v", err)
	}

	svc := e.client.WorkflowService()
	sched := &schedulepb.Schedule{
		Spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}}},
		Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
			WorkflowId: "raw", WorkflowType: &commonpb.WorkflowType{Name: "sched-echo"}, TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue},
		}}},
		State: &schedulepb.ScheduleState{Paused: true},
	}
	if _, err := svc.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{Namespace: temporalcompat.Namespace, ScheduleId: "no-request-id", Schedule: sched}); !isInvalidArgument(err) {
		t.Fatalf("a create without a request ID: %v", err)
	}
	bad := &schedulepb.Schedule{Spec: &schedulepb.ScheduleSpec{CronString: []string{"not a cron"}}, Action: sched.Action}
	if _, err := svc.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{Namespace: temporalcompat.Namespace, ScheduleId: "bad-cron", RequestId: "r", Schedule: bad}); !isInvalidArgument(err) {
		t.Fatalf("a create with an invalid cron string: %v", err)
	}
	// A create repeated with its request ID succeeds.
	req := &workflowservice.CreateScheduleRequest{Namespace: temporalcompat.Namespace, ScheduleId: "repeated", RequestId: "same", Schedule: sched}
	first, err := svc.CreateSchedule(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.CreateSchedule(ctx, req)
	if err != nil || string(again.GetConflictToken()) != string(first.GetConflictToken()) {
		t.Fatalf("a repeated create: %v", err)
	}
	if _, err := svc.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{Namespace: "other", ScheduleId: "x", RequestId: "r", Schedule: sched}); err == nil {
		t.Fatal("a create in another namespace succeeded")
	}
}

// TestScheduleMatchingTimes: ListScheduleMatchingTimes lists the action
// times after the start and up to the end.
func TestScheduleMatchingTimes(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()
	createSchedule(t, e.client, client.ScheduleOptions{
		ID: "matching", Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}}},
		Action: schedAction("matching-wf", "sched-echo", "x"), Paused: true,
	})
	h0 := time.Now().UTC().Truncate(time.Hour).Add(24 * time.Hour)
	resp, err := e.client.WorkflowService().ListScheduleMatchingTimes(ctx, &workflowservice.ListScheduleMatchingTimesRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "matching", StartTime: timestamppb.New(h0), EndTime: timestamppb.New(h0.Add(3 * time.Hour)),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]time.Time, 0, len(resp.GetStartTime()))
	for _, ts := range resp.GetStartTime() {
		got = append(got, ts.AsTime())
	}
	want := []time.Time{h0.Add(time.Hour), h0.Add(2 * time.Hour), h0.Add(3 * time.Hour)}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Fatalf("matching times: got %v, want %v", got, want)
	}
	if _, err := e.client.WorkflowService().ListScheduleMatchingTimes(ctx, &workflowservice.ListScheduleMatchingTimesRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: "missing", StartTime: timestamppb.New(h0), EndTime: timestamppb.New(h0),
	}); !isNotFound(err) {
		t.Fatalf("a missing schedule: %v", err)
	}
}

// TestScheduleRecurs: a schedule's instance recurs to keep its history short
// and keeps acting on time across the recurs.
func TestScheduleRecurs(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	temporalcompat.SetScheduleRecur(e.frontend, 2, 3)
	h := createSchedule(t, e.client, client.ScheduleOptions{ID: "recurring", Spec: everySecond(), Action: schedAction("recurring-wf", "sched-echo", "r")})
	d := waitForActions(t, h, 6)
	for _, a := range d.Info.RecentActions {
		if late := a.ActualTime.Sub(a.ScheduleTime); late > 2*time.Second {
			t.Fatalf("an action ran %s late: %+v", late, d.Info.RecentActions)
		}
	}
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	id, err := temporalcompat.ScheduleInstanceID(ctx, e.frontend, "recurring")
	if err != nil || id == "" {
		t.Fatalf("instance: %q, %v", id, err)
	}
	records, err := e.app.Storage().GetHistoryCount(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := e.app.Storage().GetArchivedHistory(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// Six actions are at least six steps, and each step and wait is a
	// record; a recur every three steps keeps a few and archives the rest.
	if records > 8 || len(archived) == 0 {
		t.Fatalf("the instance did not recur: %d history records, %d archived", records, len(archived))
	}
}

// TestScheduleSurvivesRestart: a schedule keeps acting after the process
// that ran it stops, in the next one, without a message to wake it.
func TestScheduleSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	type proc struct {
		app *romancy.App
		fe  *temporalcompat.Frontend
		c   client.Client
		w   worker.Worker
	}
	start := func() *proc {
		t.Helper()
		app := romancy.NewApp(romancy.WithDatabase(filepath.Join(dir, "t.db")), romancy.WithWorkerID("w1"),
			romancy.WithMessageCheckInterval(200*time.Millisecond), romancy.WithWorkflowResumptionInterval(200*time.Millisecond))
		fe := temporalcompat.New(app, temporalcompat.Options{TaskQueues: []string{testTaskQueue}, Logger: testLogger()})
		fe.Start()
		if err := app.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		c, err := client.Dial(fe.ClientOptions(client.Options{Logger: tlog.NewStructuredLogger(testLogger())}))
		if err != nil {
			t.Fatal(err)
		}
		w := worker.New(c, testTaskQueue, worker.Options{})
		registerScheduleWorkflows(w)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		return &proc{app: app, fe: fe, c: c, w: w}
	}
	stop := func(p *proc) { p.w.Stop(); p.c.Close(); p.fe.Stop(); _ = p.app.Shutdown(context.Background()) }

	p := start()
	h := createSchedule(t, p.c, client.ScheduleOptions{
		ID: "restart", Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 3 * time.Second}}},
		Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL, Action: schedAction("restart-wf", "sched-echo", "s"),
	})
	// Stop between two steps: an instance stopped in a step keeps its lock
	// for the lease.
	d := waitForSchedule(t, h, "an action, the next one later", func(d *client.ScheduleDescription) bool {
		return d.Info.NumActions >= 1 && len(d.Info.NextActionTimes) > 0 && time.Until(d.Info.NextActionTimes[0]) > 2*time.Second
	})
	stop(p)

	p = start()
	t.Cleanup(func() { stop(p) })
	h = p.c.ScheduleClient().GetHandle(context.Background(), "restart")
	waitForActions(t, h, d.Info.NumActions+2)
}

// TestScheduleRetention: a schedule with nothing more to do ends 7 days
// after its last event, as on a server, and its ID is free again; a paused
// one stays.
func TestScheduleRetention(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()
	idle := createSchedule(t, e.client, client.ScheduleOptions{ID: "retention-idle", Action: schedAction("retention-wf", "sched-echo", "r")})
	paused := createSchedule(t, e.client, client.ScheduleOptions{ID: "retention-paused", Action: schedAction("retention-wf", "sched-echo", "r"), Paused: true})
	if d := describeSchedule(t, idle); len(d.Info.NextActionTimes) != 0 {
		t.Fatalf("a schedule without action times has next action times %v", d.Info.NextActionTimes)
	}

	temporalcompat.SkewScheduleClock(e.frontend, 7*24*time.Hour+time.Minute)
	for _, id := range []string{"retention-idle", "retention-paused"} {
		if err := temporalcompat.WakeSchedule(ctx, e.frontend, id); err != nil {
			t.Fatal(err)
		}
	}
	for {
		_, err := idle.Describe(ctx)
		if isNotFound(err) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("the idle schedule is still there")
		case <-time.After(50 * time.Millisecond):
		}
	}
	describeSchedule(t, paused)
	createSchedule(t, e.client, client.ScheduleOptions{ID: "retention-idle", Action: schedAction("retention-wf", "sched-echo", "r")})
}

// TestScheduleRequestIDs: a patch or an update repeated with its request ID
// is applied once, and CreateSchedule answers with the initial conflict
// token although the initial patch paused the schedule, as on a server.
func TestScheduleRequestIDs(t *testing.T) {
	t.Parallel()
	e := newScheduleEnv(t)
	ctx, cancel := rpcCtx(time.Minute)
	defer cancel()
	svc := e.client.WorkflowService()
	ns := temporalcompat.Namespace
	sched := &schedulepb.Schedule{
		Spec: &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}}, StartTime: timestamppb.New(time.Now().Add(24 * time.Hour))},
		Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
			WorkflowId: "request-ids", WorkflowType: &commonpb.WorkflowType{Name: "sched-echo"}, TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue},
		}}},
	}
	created, err := svc.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{
		Namespace: ns, ScheduleId: "request-ids", RequestId: "create", Schedule: sched,
		InitialPatch: &schedulepb.SchedulePatch{Pause: "from the start"},
	})
	if err != nil {
		t.Fatal(err)
	}
	desc, err := svc.DescribeSchedule(ctx, &workflowservice.DescribeScheduleRequest{Namespace: ns, ScheduleId: "request-ids"})
	if err != nil {
		t.Fatal(err)
	}
	if string(created.GetConflictToken()) != string([]byte{0, 0, 0, 0, 0, 0, 0, 1}) || string(desc.GetConflictToken()) == string(created.GetConflictToken()) {
		t.Fatalf("create token %x, describe token %x: want the initial token, then a later one", created.GetConflictToken(), desc.GetConflictToken())
	}

	trigger := &workflowservice.PatchScheduleRequest{
		Namespace: ns, ScheduleId: "request-ids", RequestId: "trigger",
		Patch: &schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}},
	}
	for range 2 {
		if _, err := svc.PatchSchedule(ctx, trigger); err != nil {
			t.Fatal(err)
		}
	}
	h := e.client.ScheduleClient().GetHandle(ctx, "request-ids")
	waitForActions(t, h, 1)

	update := func(notes string) {
		t.Helper()
		next := proto.Clone(sched).(*schedulepb.Schedule)
		next.State = &schedulepb.ScheduleState{Paused: true, Notes: notes}
		if _, err := svc.UpdateSchedule(ctx, &workflowservice.UpdateScheduleRequest{Namespace: ns, ScheduleId: "request-ids", RequestId: "update", Schedule: next}); err != nil {
			t.Fatal(err)
		}
	}
	update("first")
	update("second")
	time.Sleep(300 * time.Millisecond)
	d := describeSchedule(t, h)
	if d.Info.NumActions != 1 || d.Schedule.State.Note != "first" {
		t.Fatalf("actions %d, notes %q: want one action and the first update", d.Info.NumActions, d.Schedule.State.Note)
	}
}
