package schedule

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var schedulerTestT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func schedulerTestPayload(value string) *commonpb.Payload {
	data, _ := json.Marshal(value)
	return &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     data,
	}
}

func schedulerTestWorkflowInfo() *workflowpb.NewWorkflowExecutionInfo {
	return &workflowpb.NewWorkflowExecutionInfo{
		WorkflowId:               "wf",
		WorkflowType:             &commonpb.WorkflowType{Name: "test-workflow"},
		TaskQueue:                &taskqueuepb.TaskQueue{Name: "test-queue"},
		Input:                    &commonpb.Payloads{Payloads: []*commonpb.Payload{schedulerTestPayload("input")}},
		WorkflowExecutionTimeout: durationpb.New(10 * time.Minute),
		WorkflowRunTimeout:       durationpb.New(5 * time.Minute),
		WorkflowTaskTimeout:      durationpb.New(10 * time.Second),
		RetryPolicy: &commonpb.RetryPolicy{
			InitialInterval:    durationpb.New(time.Second),
			BackoffCoefficient: 2,
			MaximumInterval:    durationpb.New(time.Minute),
			MaximumAttempts:    3,
		},
		Memo:   &commonpb.Memo{Fields: map[string]*commonpb.Payload{"memo": schedulerTestPayload("memo")}},
		Header: &commonpb.Header{Fields: map[string]*commonpb.Payload{"header": schedulerTestPayload("header")}},
		SearchAttributes: &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{
			"CustomKeyword": schedulerTestPayload("custom"),
		}},
		UserMetadata: &sdkpb.UserMetadata{
			Summary: schedulerTestPayload("summary"),
			Details: schedulerTestPayload("details"),
		},
		Priority: &commonpb.Priority{PriorityKey: 2, FairnessKey: "fair", FairnessWeight: 1.5},
	}
}

func schedulerHourlySpec() *schedulepb.ScheduleSpec {
	return &schedulepb.ScheduleSpec{
		Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
	}
}

func schedulerTestSchedule(policy enumspb.ScheduleOverlapPolicy) *schedulepb.Schedule {
	return schedulerTestScheduleForSpec(schedulerHourlySpec(), policy)
}

func schedulerTestScheduleForSpec(spec *schedulepb.ScheduleSpec, policy enumspb.ScheduleOverlapPolicy) *schedulepb.Schedule {
	return &schedulepb.Schedule{
		Spec: spec,
		Action: &schedulepb.ScheduleAction{
			Action: &schedulepb.ScheduleAction_StartWorkflow{StartWorkflow: schedulerTestWorkflowInfo()},
		},
		Policies: &schedulepb.SchedulePolicies{OverlapPolicy: policy},
		State:    &schedulepb.ScheduleState{},
	}
}

func mustScheduler(t *testing.T, sched *schedulepb.Schedule, patch *schedulepb.SchedulePatch, now time.Time) *Scheduler {
	t.Helper()
	s, err := New("ns", "ns-id", "sched", sched, patch, now)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return s
}

func schedulerToken(value int64) []byte {
	token := make([]byte, 8)
	binary.BigEndian.PutUint64(token, uint64(value))
	return token
}

func schedulerWorkflowID(base string, nominal time.Time) string {
	return base + "-" + nominal.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func decodeSchedulerPayloadString(t *testing.T, payload *commonpb.Payload) string {
	t.Helper()
	if payload == nil {
		t.Fatalf("payload is nil")
	}
	var value string
	if err := json.Unmarshal(payload.Data, &value); err != nil {
		t.Fatalf("payload data %q is not a JSON string: %v", payload.Data, err)
	}
	return value
}

func requirePayloadMetadata(t *testing.T, payload *commonpb.Payload, payloadType string) {
	t.Helper()
	if got := string(payload.Metadata["encoding"]); got != "json/plain" {
		t.Fatalf("payload encoding metadata = %q, want json/plain", got)
	}
	if got := string(payload.Metadata["type"]); got != payloadType {
		t.Fatalf("payload type metadata = %q, want %q", got, payloadType)
	}
}

func requireTimestampTimes(t *testing.T, got []*timestamppb.Timestamp, want ...time.Time) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("timestamp count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !got[i].AsTime().Equal(want[i]) {
			t.Fatalf("timestamp[%d] = %s, want %s", i, got[i].AsTime().Format(time.RFC3339Nano), want[i].Format(time.RFC3339Nano))
		}
	}
}

func requireBufferedNominalTimes(t *testing.T, got []BufferedStart, want ...time.Time) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("buffered start count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !got[i].Nominal.Equal(want[i]) {
			t.Fatalf("buffered nominal[%d] = %s, want %s", i, got[i].Nominal.Format(time.RFC3339Nano), want[i].Format(time.RFC3339Nano))
		}
	}
}

func actionsForTest(t *testing.T, s *Scheduler) []Action {
	t.Helper()
	actions, again := s.Actions()
	if again {
		t.Fatalf("Actions() again = true, want false")
	}
	return actions
}

func requireBackfills(t *testing.T, got []Backfill, want ...Backfill) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("backfill count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !got[i].After.Equal(want[i].After) || !got[i].End.Equal(want[i].End) || got[i].OverlapPolicy != want[i].OverlapPolicy {
			t.Fatalf("backfill[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func startFirstScheduledWorkflow(t *testing.T, s *Scheduler, runID string) Action {
	t.Helper()
	startedAt := schedulerTestT0.Add(time.Hour)
	s.Advance(startedAt)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() = %v, want one start", actions)
	}
	s.Started(actions[0], runID, startedAt.Add(time.Second))
	return actions[0]
}

func closeStartedAction(s *Scheduler, action Action, runID string, status enumspb.WorkflowExecutionStatus, result *commonpb.Payloads, failure *failurepb.Failure) {
	s.Closed(&commonpb.WorkflowExecution{
		WorkflowId: action.Start.WorkflowId,
		RunId:      runID,
	}, status, result, failure)
}

func testUTCTimezoneData() []byte {
	out := make([]byte, 0, 54)
	out = append(out, 'T', 'Z', 'i', 'f', 0)
	out = append(out, make([]byte, 15)...)
	var count [4]byte
	for _, value := range []uint32{0, 0, 0, 0, 1, 4} {
		binary.BigEndian.PutUint32(count[:], value)
		out = append(out, count[:]...)
	}
	out = append(out, 0, 0, 0, 0, 0, 0)
	out = append(out, 'U', 'T', 'C', 0)
	return out
}

func TestSchedulerValidation(t *testing.T) {
	valid := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)

	cases := []struct {
		name   string
		mutate func(*schedulepb.Schedule)
		want   string
	}{
		{
			name: "missing spec",
			mutate: func(s *schedulepb.Schedule) {
				s.Spec = nil
			},
			want: "invalid schedule: ",
		},
		{
			name: "compile failure",
			mutate: func(s *schedulepb.Schedule) {
				s.Spec = &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{}}}
			},
			want: "invalid schedule: invalid schedule spec: ",
		},
		{
			name: "missing action",
			mutate: func(s *schedulepb.Schedule) {
				s.Action = nil
			},
			want: "invalid schedule: ",
		},
		{
			name: "empty workflow id",
			mutate: func(s *schedulepb.Schedule) {
				s.GetAction().GetStartWorkflow().WorkflowId = ""
			},
			want: "invalid schedule: ",
		},
		{
			name: "empty workflow type",
			mutate: func(s *schedulepb.Schedule) {
				s.GetAction().GetStartWorkflow().WorkflowType.Name = ""
			},
			want: "invalid schedule: ",
		},
		{
			name: "empty task queue",
			mutate: func(s *schedulepb.Schedule) {
				s.GetAction().GetStartWorkflow().TaskQueue.Name = ""
			},
			want: "invalid schedule: ",
		},
		{
			name: "negative catchup window",
			mutate: func(s *schedulepb.Schedule) {
				s.Policies.CatchupWindow = durationpb.New(-time.Second)
			},
			want: "invalid schedule: ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sched := proto.Clone(valid).(*schedulepb.Schedule)
			tc.mutate(sched)
			if _, err := New("ns", "ns-id", "sched", sched, nil, schedulerTestT0); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("New() error = %v, want prefix %q", err, tc.want)
			}
		})
	}

	if _, err := New("ns", "ns-id", "sched", nil, nil, schedulerTestT0); err == nil || !strings.HasPrefix(err.Error(), "invalid schedule: ") {
		t.Fatalf("New(nil) error = %v, want invalid schedule prefix", err)
	}
}

func TestSchedulerBasicStartAndStarted(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	s := mustScheduler(t, sched, nil, schedulerTestT0)
	if !s.Info.CreateTime.AsTime().Equal(schedulerTestT0) {
		t.Fatalf("CreateTime = %s, want %s", s.Info.CreateTime.AsTime(), schedulerTestT0)
	}
	if s.Info.UpdateTime != nil {
		t.Fatalf("UpdateTime = %v, want nil", s.Info.UpdateTime)
	}
	if !s.LastProcessed.Equal(schedulerTestT0) || s.ConflictToken != 1 {
		t.Fatalf("initial LastProcessed/ConflictToken = %s/%d, want %s/1", s.LastProcessed, s.ConflictToken, schedulerTestT0)
	}

	nominal := schedulerTestT0.Add(time.Hour)
	s.Advance(nominal)
	if !s.LastProcessed.Equal(nominal) {
		t.Fatalf("LastProcessed = %s, want %s", s.LastProcessed, nominal)
	}
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("Actions() count = %d, want 1", len(actions))
	}
	action := actions[0]
	if action.Kind != ActionStart {
		t.Fatalf("action kind = %v, want ActionStart", action.Kind)
	}
	if !action.Buffered.Nominal.Equal(nominal) || !action.Buffered.Actual.Equal(nominal) {
		t.Fatalf("buffered times = (%s, %s), want %s", action.Buffered.Nominal, action.Buffered.Actual, nominal)
	}
	if action.Buffered.Manual {
		t.Fatalf("scheduled start is marked manual")
	}
	if action.Overlapping {
		t.Fatalf("first start is marked overlapping")
	}

	request := action.Start
	wantWorkflowID := schedulerWorkflowID("wf", nominal)
	if request.WorkflowId != wantWorkflowID {
		t.Fatalf("workflow id = %q, want %q", request.WorkflowId, wantWorkflowID)
	}
	if request.Namespace != "ns" {
		t.Fatalf("namespace = %q, want ns", request.Namespace)
	}
	if request.Identity != "temporal-scheduler-ns-sched" {
		t.Fatalf("identity = %q, want temporal-scheduler-ns-sched", request.Identity)
	}
	if request.RequestId != "" {
		t.Fatalf("request id = %q, want empty", request.RequestId)
	}
	if request.WorkflowIdReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE {
		t.Fatalf("reuse policy = %v, want ALLOW_DUPLICATE", request.WorkflowIdReusePolicy)
	}

	w := sched.GetAction().GetStartWorkflow()
	if !proto.Equal(request.WorkflowType, w.WorkflowType) {
		t.Fatalf("workflow type = %v, want %v", request.WorkflowType, w.WorkflowType)
	}
	if !proto.Equal(request.TaskQueue, w.TaskQueue) {
		t.Fatalf("task queue = %v, want %v", request.TaskQueue, w.TaskQueue)
	}
	if !proto.Equal(request.Input, w.Input) {
		t.Fatalf("input = %v, want %v", request.Input, w.Input)
	}
	if !proto.Equal(request.WorkflowExecutionTimeout, w.WorkflowExecutionTimeout) ||
		!proto.Equal(request.WorkflowRunTimeout, w.WorkflowRunTimeout) ||
		!proto.Equal(request.WorkflowTaskTimeout, w.WorkflowTaskTimeout) {
		t.Fatalf("timeouts were not copied")
	}
	if !proto.Equal(request.RetryPolicy, w.RetryPolicy) {
		t.Fatalf("retry policy = %v, want %v", request.RetryPolicy, w.RetryPolicy)
	}
	if !proto.Equal(request.Memo, w.Memo) {
		t.Fatalf("memo = %v, want %v", request.Memo, w.Memo)
	}
	if !proto.Equal(request.Header, w.Header) {
		t.Fatalf("header = %v, want %v", request.Header, w.Header)
	}
	if !proto.Equal(request.UserMetadata, w.UserMetadata) {
		t.Fatalf("user metadata = %v, want %v", request.UserMetadata, w.UserMetadata)
	}
	if !proto.Equal(request.Priority, w.Priority) {
		t.Fatalf("priority = %v, want %v", request.Priority, w.Priority)
	}
	if !proto.Equal(request.SearchAttributes.IndexedFields["CustomKeyword"], w.SearchAttributes.IndexedFields["CustomKeyword"]) {
		t.Fatalf("custom search attribute was not copied")
	}

	startTimePayload := request.SearchAttributes.IndexedFields["TemporalScheduledStartTime"]
	requirePayloadMetadata(t, startTimePayload, "Datetime")
	if got, want := decodeSchedulerPayloadString(t, startTimePayload), nominal.UTC().Format(time.RFC3339Nano); got != want {
		t.Fatalf("scheduled start time attribute = %q, want %q", got, want)
	}
	scheduledByPayload := request.SearchAttributes.IndexedFields["TemporalScheduledById"]
	requirePayloadMetadata(t, scheduledByPayload, "Keyword")
	if got := decodeSchedulerPayloadString(t, scheduledByPayload); got != "sched" {
		t.Fatalf("scheduled-by attribute = %q, want sched", got)
	}

	startedAt := nominal.Add(2 * time.Second)
	s.Started(action, "run-1", startedAt)
	if s.Info.ActionCount != 1 {
		t.Fatalf("ActionCount = %d, want 1", s.Info.ActionCount)
	}
	if len(s.Info.RunningWorkflows) != 1 {
		t.Fatalf("RunningWorkflows count = %d, want 1", len(s.Info.RunningWorkflows))
	}
	running := s.Info.RunningWorkflows[0]
	if running.WorkflowId != wantWorkflowID || running.RunId != "run-1" {
		t.Fatalf("running execution = %v, want %s/run-1", running, wantWorkflowID)
	}
	if len(s.Info.RecentActions) != 1 {
		t.Fatalf("RecentActions count = %d, want 1", len(s.Info.RecentActions))
	}
	recent := s.Info.RecentActions[0]
	if !recent.ScheduleTime.AsTime().Equal(nominal) {
		t.Fatalf("recent schedule time = %s, want %s", recent.ScheduleTime.AsTime(), nominal)
	}
	if !recent.ActualTime.AsTime().Equal(startedAt) {
		t.Fatalf("recent actual time = %s, want %s", recent.ActualTime.AsTime(), startedAt)
	}
	if recent.StartWorkflowResult.WorkflowId != wantWorkflowID || recent.StartWorkflowResult.RunId != "run-1" {
		t.Fatalf("recent execution = %v, want %s/run-1", recent.StartWorkflowResult, wantWorkflowID)
	}
	if recent.StartWorkflowStatus != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("recent status = %v, want RUNNING", recent.StartWorkflowStatus)
	}
}

func TestSchedulerKeepOriginalWorkflowID(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	sched.Policies.KeepOriginalWorkflowId = true
	s := mustScheduler(t, sched, nil, schedulerTestT0)
	nominal := schedulerTestT0.Add(time.Hour)
	s.Advance(nominal)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("Actions() count = %d, want 1", len(actions))
	}
	if actions[0].Start.WorkflowId != "wf" {
		t.Fatalf("workflow id = %q, want original wf", actions[0].Start.WorkflowId)
	}
}

func TestSchedulerOverlapSkip(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	startFirstScheduledWorkflow(t, s, "run-1")

	second := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(second)
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("Actions() count = %d, want 0", len(actions))
	}
	if s.Info.OverlapSkipped != 1 {
		t.Fatalf("OverlapSkipped = %d, want 1", s.Info.OverlapSkipped)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
}

func TestSchedulerOverlapBufferOne(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE), nil, schedulerTestT0)
	first := startFirstScheduledWorkflow(t, s, "run-1")

	through := schedulerTestT0.Add(3 * time.Hour)
	s.Advance(through)
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("Actions() while running count = %d, want 0", len(actions))
	}
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count = %d, want 1", len(s.Buffer))
	}
	if s.Info.OverlapSkipped != 1 {
		t.Fatalf("OverlapSkipped = %d, want 1", s.Info.OverlapSkipped)
	}
	if want := schedulerTestT0.Add(2 * time.Hour); !s.Buffer[0].Nominal.Equal(want) {
		t.Fatalf("buffered nominal = %s, want %s", s.Buffer[0].Nominal, want)
	}

	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() after close = %v, want one start", actions)
	}
	if want := schedulerTestT0.Add(2 * time.Hour); !actions[0].Buffered.Nominal.Equal(want) {
		t.Fatalf("started nominal = %s, want %s", actions[0].Buffered.Nominal, want)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count after close = %d, want 0", len(s.Buffer))
	}
}

func TestSchedulerOverlapBufferAll(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL), nil, schedulerTestT0)
	first := startFirstScheduledWorkflow(t, s, "run-1")

	through := schedulerTestT0.Add(4 * time.Hour)
	s.Advance(through)
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("Actions() while running count = %d, want 0", len(actions))
	}
	requireBufferedNominalTimes(t, s.Buffer,
		schedulerTestT0.Add(2*time.Hour),
		schedulerTestT0.Add(3*time.Hour),
		schedulerTestT0.Add(4*time.Hour),
	)

	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
	runIDs := []string{"run-2", "run-3", "run-4"}
	for index, want := range []time.Time{
		schedulerTestT0.Add(2 * time.Hour),
		schedulerTestT0.Add(3 * time.Hour),
		schedulerTestT0.Add(4 * time.Hour),
	} {
		actions := actionsForTest(t, s)
		if len(actions) != 1 {
			t.Fatalf("release %d: Actions() count = %d, want 1", index, len(actions))
		}
		if !actions[0].Buffered.Nominal.Equal(want) {
			t.Fatalf("release %d nominal = %s, want %s", index, actions[0].Buffered.Nominal, want)
		}
		if len(s.Buffer) != 2-index {
			t.Fatalf("release %d: Buffer count = %d, want %d", index, len(s.Buffer), 2-index)
		}
		runID := runIDs[index]
		s.Started(actions[0], runID, through)
		closeStartedAction(s, actions[0], runID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
	}
}

func TestSchedulerOverlapCancelOther(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER), nil, schedulerTestT0)
	first := startFirstScheduledWorkflow(t, s, "run-1")

	second := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(second)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionCancel {
		t.Fatalf("Actions() = %v, want one cancel", actions)
	}
	running := s.Info.RunningWorkflows[0]
	if actions[0].Execution.WorkflowId != running.WorkflowId || actions[0].Execution.RunId != running.RunId {
		t.Fatalf("cancel execution = %v, want %v", actions[0].Execution, running)
	}
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count = %d, want 1", len(s.Buffer))
	}

	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED, nil, nil)
	actions = actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() after cancellation = %v, want one start", actions)
	}
	if !actions[0].Buffered.Nominal.Equal(second) {
		t.Fatalf("started nominal = %s, want %s", actions[0].Buffered.Nominal, second)
	}
}

func TestSchedulerOverlapTerminateOther(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER), nil, schedulerTestT0)
	first := startFirstScheduledWorkflow(t, s, "run-1")

	second := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(second)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionTerminate {
		t.Fatalf("Actions() = %v, want one terminate", actions)
	}
	running := s.Info.RunningWorkflows[0]
	if actions[0].Execution.WorkflowId != running.WorkflowId || actions[0].Execution.RunId != running.RunId {
		t.Fatalf("terminate execution = %v, want %v", actions[0].Execution, running)
	}
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count = %d, want 1", len(s.Buffer))
	}

	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED, nil, nil)
	actions = actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() after termination = %v, want one start", actions)
	}
	if !actions[0].Buffered.Nominal.Equal(second) {
		t.Fatalf("started nominal = %s, want %s", actions[0].Buffered.Nominal, second)
	}
}

func TestSchedulerOverlapAllowAll(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)

	triggerTime := schedulerTestT0
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP}}, triggerTime)
	firstActions := actionsForTest(t, s)
	if len(firstActions) != 1 || firstActions[0].Kind != ActionStart {
		t.Fatalf("trigger Actions() = %v, want one start", firstActions)
	}
	if firstActions[0].Overlapping {
		t.Fatalf("explicit SKIP trigger is marked overlapping")
	}
	s.Started(firstActions[0], "run-1", triggerTime)

	second := schedulerTestT0.Add(time.Hour)
	s.Advance(second)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() = %v, want one start", actions)
	}
	if !actions[0].Overlapping {
		t.Fatalf("ALLOW_ALL start while running is not marked overlapping")
	}
	s.Started(actions[0], "run-2", second)
	if len(s.Info.RunningWorkflows) != 1 {
		t.Fatalf("RunningWorkflows count = %d, want 1 (overlapping starts are untracked)", len(s.Info.RunningWorkflows))
	}
	if s.Info.ActionCount != 2 {
		t.Fatalf("ActionCount = %d, want 2", s.Info.ActionCount)
	}
}

func TestSchedulerOverlapAllowAllWithoutRunning(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	nominal := schedulerTestT0.Add(time.Hour)
	s.Advance(nominal)

	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart || !actions[0].Overlapping {
		t.Fatalf("ALLOW_ALL actions = %v, want one overlapping start", actions)
	}
	s.Started(actions[0], "run-1", nominal)
	if len(s.Info.RunningWorkflows) != 0 {
		t.Fatalf("RunningWorkflows count = %d, want 0", len(s.Info.RunningWorkflows))
	}
	if s.Info.ActionCount != 1 {
		t.Fatalf("ActionCount = %d, want 1", s.Info.ActionCount)
	}
}

func TestSchedulerOverlapCancelOtherReplacesBufferedStart(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER), nil, schedulerTestT0)
	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)

	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() = %v, want one start", actions)
	}
	if !actions[0].Buffered.Nominal.Equal(through) {
		t.Fatalf("started nominal = %s, want replacement at %s", actions[0].Buffered.Nominal, through)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
	if s.Info.OverlapSkipped != 0 {
		t.Fatalf("OverlapSkipped = %d, want 0", s.Info.OverlapSkipped)
	}
}

func TestSchedulerOverlapTerminateOtherReplacesBufferedStart(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER), nil, schedulerTestT0)
	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)

	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("Actions() = %v, want one start", actions)
	}
	if !actions[0].Buffered.Nominal.Equal(through) {
		t.Fatalf("started nominal = %s, want replacement at %s", actions[0].Buffered.Nominal, through)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
	if s.Info.OverlapSkipped != 0 {
		t.Fatalf("OverlapSkipped = %d, want 0", s.Info.OverlapSkipped)
	}
}

func TestSchedulerActionsEmitsOverlappingStartsFirst(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	scheduled := schedulerTestT0.Add(time.Hour)
	s.Advance(scheduled)
	triggerTime := scheduled.Add(time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL}}, triggerTime)

	actions := actionsForTest(t, s)
	if len(actions) != 2 {
		t.Fatalf("Actions() count = %d, want 2", len(actions))
	}
	if !actions[0].Buffered.Manual || !actions[0].Buffered.Nominal.Equal(triggerTime) || !actions[0].Overlapping {
		t.Fatalf("first action buffered start = %+v, want overlapping manual trigger at %s", actions[0].Buffered, triggerTime)
	}
	if actions[1].Buffered.Manual || !actions[1].Buffered.Nominal.Equal(scheduled) || actions[1].Overlapping {
		t.Fatalf("second action buffered start = %+v, want non-overlapping scheduled start at %s", actions[1].Buffered, scheduled)
	}
}

func TestSchedulerCancelOtherDropsAllowAllStarts(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	first := startFirstScheduledWorkflow(t, s, "run-1")

	allowTime := schedulerTestT0.Add(90 * time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL}}, allowTime)
	cancelTime := allowTime.Add(time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER}}, cancelTime)

	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionCancel {
		t.Fatalf("Actions() = %v, want only one cancel", actions)
	}
	running := s.Info.RunningWorkflows[0]
	if actions[0].Execution.WorkflowId != running.WorkflowId || actions[0].Execution.RunId != running.RunId {
		t.Fatalf("cancel execution = %v, want %v", actions[0].Execution, running)
	}
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count = %d, want 1", len(s.Buffer))
	}
	buffered := s.Buffer[0]
	if !buffered.Nominal.Equal(cancelTime) || !buffered.Manual || buffered.OverlapPolicy != enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER {
		t.Fatalf("buffered start = %+v, want manual CANCEL_OTHER at %s", buffered, cancelTime)
	}

	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED, nil, nil)
	actions = actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart || !actions[0].Buffered.Nominal.Equal(cancelTime) {
		t.Fatalf("post-cancel actions = %v, want CANCEL_OTHER start at %s", actions, cancelTime)
	}
}

func TestSchedulerCatchupWindow(t *testing.T) {
	t.Run("ten minute window", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(10 * time.Minute)}},
		}
		sched := schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
		sched.Policies.CatchupWindow = durationpb.New(10 * time.Minute)
		s := mustScheduler(t, sched, nil, schedulerTestT0)

		now := schedulerTestT0.Add(3 * time.Hour)
		s.Advance(now)
		if s.Info.MissedCatchupWindow != 16 {
			t.Fatalf("MissedCatchupWindow = %d, want 16", s.Info.MissedCatchupWindow)
		}
		requireBufferedNominalTimes(t, s.Buffer,
			schedulerTestT0.Add(170*time.Minute),
			schedulerTestT0.Add(180*time.Minute),
		)
		if actions := actionsForTest(t, s); len(actions) != 2 {
			t.Fatalf("Actions() count = %d, want 2", len(actions))
		}
	})

	t.Run("default is 365 days", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
		now := schedulerTestT0.Add(48 * time.Hour)
		s.Advance(now)
		if s.Info.MissedCatchupWindow != 0 {
			t.Fatalf("MissedCatchupWindow = %d, want 0", s.Info.MissedCatchupWindow)
		}
		if len(s.Buffer) != 48 {
			t.Fatalf("Buffer count = %d, want 48", len(s.Buffer))
		}
	})

	t.Run("minimum is ten seconds", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{
			Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(5 * time.Second)}},
		}
		sched := schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
		sched.Policies.CatchupWindow = durationpb.New(time.Second)
		s := mustScheduler(t, sched, nil, schedulerTestT0)

		now := schedulerTestT0.Add(30 * time.Second)
		s.Advance(now)
		if s.Info.MissedCatchupWindow != 3 {
			t.Fatalf("MissedCatchupWindow = %d, want 3", s.Info.MissedCatchupWindow)
		}
		requireBufferedNominalTimes(t, s.Buffer,
			schedulerTestT0.Add(20*time.Second),
			schedulerTestT0.Add(25*time.Second),
			schedulerTestT0.Add(30*time.Second),
		)
	})
}

func TestSchedulerPauseAndUnpause(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	s.Patch(&schedulepb.SchedulePatch{Pause: "paused for test"}, schedulerTestT0)
	if !s.Schedule.State.Paused {
		t.Fatalf("schedule is not paused")
	}
	if s.Schedule.State.Notes != "paused for test" {
		t.Fatalf("notes = %q, want paused for test", s.Schedule.State.Notes)
	}
	if s.ConflictToken != 2 {
		t.Fatalf("ConflictToken = %d, want 2", s.ConflictToken)
	}

	first := schedulerTestT0.Add(time.Hour)
	s.Advance(first)
	if !s.LastProcessed.Equal(first) {
		t.Fatalf("paused LastProcessed = %s, want advanced watermark %s", s.LastProcessed, first)
	}
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("paused Actions() count = %d, want 0", len(actions))
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("paused Buffer count = %d, want 0", len(s.Buffer))
	}
	if s.Info.ActionCount != 0 || s.Info.OverlapSkipped != 0 || s.Info.MissedCatchupWindow != 0 {
		t.Fatalf("paused actions were counted: action=%d overlap=%d missed=%d", s.Info.ActionCount, s.Info.OverlapSkipped, s.Info.MissedCatchupWindow)
	}

	second := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(second)
	if !s.LastProcessed.Equal(second) {
		t.Fatalf("paused LastProcessed = %s, want advanced watermark %s", s.LastProcessed, second)
	}
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("paused Actions() at second time count = %d, want 0", len(actions))
	}
	if s.ConflictToken != 2 {
		t.Fatalf("ConflictToken after skipped paused range = %d, want unchanged 2", s.ConflictToken)
	}
	s.Patch(&schedulepb.SchedulePatch{Unpause: "resumed"}, second)
	if s.Schedule.State.Paused {
		t.Fatalf("schedule is still paused")
	}
	if s.Schedule.State.Notes != "resumed" {
		t.Fatalf("notes = %q, want resumed", s.Schedule.State.Notes)
	}
	if s.ConflictToken != 3 {
		t.Fatalf("ConflictToken = %d, want 3", s.ConflictToken)
	}

	third := schedulerTestT0.Add(3 * time.Hour)
	s.Advance(third)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || !actions[0].Buffered.Nominal.Equal(third) {
		t.Fatalf("Actions() after unpause = %v, want start at %s", actions, third)
	}
}

func TestSchedulerTriggerWhilePausedAndOverlapOverride(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	s.Patch(&schedulepb.SchedulePatch{Pause: "paused"}, schedulerTestT0)

	triggerTime := schedulerTestT0.Add(30*time.Minute + 123456789*time.Nanosecond)
	s.Patch(&schedulepb.SchedulePatch{
		TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{
			ScheduledTime: timestamppb.New(schedulerTestT0),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
		},
	}, triggerTime)
	actions := actionsForTest(t, s)
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("trigger while paused Actions() = %v, want one start", actions)
	}
	if !actions[0].Buffered.Manual || !actions[0].Buffered.Nominal.Equal(triggerTime) || !actions[0].Buffered.Actual.Equal(triggerTime) {
		t.Fatalf("trigger buffered start = %+v, want manual at %s", actions[0].Buffered, triggerTime)
	}
	if actions[0].Overlapping {
		t.Fatalf("explicit SKIP trigger is marked overlapping")
	}
	if actions[0].Start.WorkflowId != schedulerWorkflowID("wf", triggerTime) {
		t.Fatalf("trigger workflow id = %q, want second-truncated id %q", actions[0].Start.WorkflowId, schedulerWorkflowID("wf", triggerTime))
	}
	startTimePayload := actions[0].Start.SearchAttributes.IndexedFields["TemporalScheduledStartTime"]
	if got, want := decodeSchedulerPayloadString(t, startTimePayload), triggerTime.UTC().Truncate(time.Second).Format(time.RFC3339Nano); got != want {
		t.Fatalf("trigger search attribute time = %q, want second-truncated time %q", got, want)
	}
	s.Started(actions[0], "run-trigger", triggerTime)

	s.Patch(&schedulepb.SchedulePatch{
		TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP},
	}, triggerTime.Add(time.Minute))
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("SKIP trigger while running count = %d, want 0", len(actions))
	}
	if s.Info.OverlapSkipped != 1 {
		t.Fatalf("OverlapSkipped = %d, want 1", s.Info.OverlapSkipped)
	}

	s.Patch(&schedulepb.SchedulePatch{
		TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL},
	}, triggerTime.Add(2*time.Minute))
	actions = actionsForTest(t, s)
	if len(actions) != 1 || !actions[0].Overlapping {
		t.Fatalf("ALLOW_ALL trigger while running = %v, want one overlapping start", actions)
	}
}

func TestSchedulerManualStartsIgnorePauseAndRemainingActions(t *testing.T) {
	t.Run("trigger while out of remaining actions", func(t *testing.T) {
		sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		sched.State.LimitedActions = true
		sched.State.RemainingActions = 0
		s := mustScheduler(t, sched, nil, schedulerTestT0)

		triggerTime := schedulerTestT0.Add(15 * time.Minute)
		s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}}, triggerTime)
		actions := actionsForTest(t, s)
		if len(actions) != 1 || actions[0].Kind != ActionStart || !actions[0].Buffered.Manual {
			t.Fatalf("trigger actions = %v, want one manual start", actions)
		}
		if s.Schedule.State.RemainingActions != 0 {
			t.Fatalf("RemainingActions = %d, want unchanged 0", s.Schedule.State.RemainingActions)
		}
		if s.ConflictToken != 1 {
			t.Fatalf("ConflictToken = %d, want unchanged 1", s.ConflictToken)
		}
	})

	t.Run("backfill while paused", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
		s.Patch(&schedulepb.SchedulePatch{Pause: "paused"}, schedulerTestT0)
		start := schedulerTestT0.Add(time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(start),
			EndTime:       timestamppb.New(start),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
		}}}, schedulerTestT0.Add(2*time.Hour))

		s.ProcessBackfills()
		requireBufferedNominalTimes(t, s.Buffer, start)
		actions := actionsForTest(t, s)
		if len(actions) != 1 || actions[0].Kind != ActionStart || !actions[0].Buffered.Manual {
			t.Fatalf("backfill actions = %v, want one manual start", actions)
		}
		if len(s.Backfills) != 0 {
			t.Fatalf("Backfills count after one-time backfill = %d, want 0", len(s.Backfills))
		}
	})
}

func TestSchedulerBackfill(t *testing.T) {
	t.Run("allow all ignores catchup window", func(t *testing.T) {
		sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		sched.Policies.CatchupWindow = durationpb.New(10 * time.Minute)
		s := mustScheduler(t, sched, nil, schedulerTestT0)
		now := schedulerTestT0.Add(10 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(schedulerTestT0.Add(time.Hour)),
			EndTime:       timestamppb.New(schedulerTestT0.Add(3 * time.Hour)),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}}}, now)
		if len(s.Backfills) != 1 {
			t.Fatalf("queued Backfills count = %d, want 1", len(s.Backfills))
		}
		if len(s.Buffer) != 0 {
			t.Fatalf("Patch buffered starts directly: Buffer count = %d, want 0", len(s.Buffer))
		}
		s.ProcessBackfills()
		if len(s.Backfills) != 0 {
			t.Fatalf("Backfills count after processing = %d, want 0", len(s.Backfills))
		}
		if !s.LastProcessed.Equal(schedulerTestT0) {
			t.Fatalf("LastProcessed = %s, want unchanged %s", s.LastProcessed, schedulerTestT0)
		}
		if len(s.Buffer) != 3 {
			t.Fatalf("backfill Buffer count = %d, want 3", len(s.Buffer))
		}
		actions := actionsForTest(t, s)
		if len(actions) != 3 {
			t.Fatalf("backfill Actions() count = %d, want 3", len(actions))
		}
		wantOrder := []time.Time{
			schedulerTestT0.Add(time.Hour),
			schedulerTestT0.Add(2 * time.Hour),
			schedulerTestT0.Add(3 * time.Hour),
		}
		for i, want := range wantOrder {
			if !actions[i].Buffered.Nominal.Equal(want) {
				t.Fatalf("backfill action %d nominal = %s, want %s", i, actions[i].Buffered.Nominal, want)
			}
			if !actions[i].Buffered.Manual {
				t.Fatalf("backfill action %d is not manual", i)
			}
			if !actions[i].Overlapping {
				t.Fatalf("ALLOW_ALL backfill action %d is not overlapping", i)
			}
		}
	})

	t.Run("skip starts only first", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
		now := schedulerTestT0.Add(10 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(schedulerTestT0.Add(time.Hour)),
			EndTime:       timestamppb.New(schedulerTestT0.Add(3 * time.Hour)),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
		}}}, now)
		s.ProcessBackfills()
		actions := actionsForTest(t, s)
		if len(actions) != 1 {
			t.Fatalf("backfill Actions() count = %d, want 1", len(actions))
		}
		if want := schedulerTestT0.Add(time.Hour); !actions[0].Buffered.Nominal.Equal(want) {
			t.Fatalf("backfill nominal = %s, want %s", actions[0].Buffered.Nominal, want)
		}
		if s.Info.OverlapSkipped != 2 {
			t.Fatalf("OverlapSkipped = %d, want 2", s.Info.OverlapSkipped)
		}
	})
}

func TestSchedulerBackfillIgnoresUpdateTime(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	updateTime := schedulerTestT0.Add(10 * time.Hour)
	if err := s.Update(schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), 0, updateTime); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
		StartTime:     timestamppb.New(schedulerTestT0.Add(time.Hour)),
		EndTime:       timestamppb.New(schedulerTestT0.Add(3 * time.Hour)),
		OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
	}}}, schedulerTestT0.Add(11*time.Hour))
	s.ProcessBackfills()
	requireBufferedNominalTimes(t, s.Buffer,
		schedulerTestT0.Add(time.Hour),
		schedulerTestT0.Add(2*time.Hour),
		schedulerTestT0.Add(3*time.Hour),
	)
}

func TestSchedulerProcessBackfills(t *testing.T) {
	t.Run("twenty five hours in three calls", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
		start := schedulerTestT0.Add(time.Hour)
		end := schedulerTestT0.Add(25 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(start),
			EndTime:       timestamppb.New(end),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}}}, schedulerTestT0.Add(26*time.Hour))

		s.ProcessBackfills()
		if len(s.Buffer) != 10 {
			t.Fatalf("first ProcessBackfills() Buffer count = %d, want 10", len(s.Buffer))
		}
		requireBackfills(t, s.Backfills, Backfill{After: schedulerTestT0.Add(10 * time.Hour), End: end, OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL})

		s.ProcessBackfills()
		if len(s.Buffer) != 20 {
			t.Fatalf("second ProcessBackfills() Buffer count = %d, want 20", len(s.Buffer))
		}
		requireBackfills(t, s.Backfills, Backfill{After: schedulerTestT0.Add(20 * time.Hour), End: end, OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL})

		s.ProcessBackfills()
		if len(s.Buffer) != 25 {
			t.Fatalf("third ProcessBackfills() Buffer count = %d, want 25", len(s.Buffer))
		}
		if len(s.Backfills) != 0 {
			t.Fatalf("Backfills count after third call = %d, want 0", len(s.Backfills))
		}
		for i := 0; i < 25; i++ {
			want := schedulerTestT0.Add(time.Duration(i+1) * time.Hour)
			if !s.Buffer[i].Nominal.Equal(want) || !s.Buffer[i].Manual {
				t.Fatalf("buffered backfill %d = %+v, want manual nominal %s", i, s.Buffer[i], want)
			}
		}
	})

	t.Run("multiple backfills stay in order across the ten start limit", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
		firstEnd := schedulerTestT0.Add(6 * time.Hour)
		secondStart := schedulerTestT0.Add(7 * time.Hour)
		secondEnd := schedulerTestT0.Add(12 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{
			{StartTime: timestamppb.New(schedulerTestT0.Add(time.Hour)), EndTime: timestamppb.New(firstEnd), OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL},
			{StartTime: timestamppb.New(secondStart), EndTime: timestamppb.New(secondEnd), OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL},
		}}, schedulerTestT0.Add(13*time.Hour))

		s.ProcessBackfills()
		if len(s.Buffer) != 10 {
			t.Fatalf("first ProcessBackfills() Buffer count = %d, want 10", len(s.Buffer))
		}
		for i := 0; i < 10; i++ {
			want := schedulerTestT0.Add(time.Duration(i+1) * time.Hour)
			if !s.Buffer[i].Nominal.Equal(want) {
				t.Fatalf("ordered buffer nominal[%d] = %s, want %s", i, s.Buffer[i].Nominal, want)
			}
		}
		requireBackfills(t, s.Backfills, Backfill{After: schedulerTestT0.Add(10 * time.Hour), End: secondEnd, OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL})

		s.ProcessBackfills()
		requireBufferedNominalTimes(t, s.Buffer[10:],
			schedulerTestT0.Add(11*time.Hour),
			schedulerTestT0.Add(12*time.Hour),
		)
		if len(s.Backfills) != 0 {
			t.Fatalf("Backfills count after second call = %d, want 0", len(s.Backfills))
		}
	})

	t.Run("full half buffer stops all backfill work", func(t *testing.T) {
		spec := &schedulepb.ScheduleSpec{Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Second)}}}
		s := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL), nil, schedulerTestT0)
		s.Advance(schedulerTestT0.Add(500 * time.Second))
		if len(s.Buffer) != 500 {
			t.Fatalf("setup Buffer count = %d, want 500", len(s.Buffer))
		}
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(schedulerTestT0.Add(time.Hour)),
			EndTime:       timestamppb.New(schedulerTestT0.Add(2 * time.Hour)),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}}}, schedulerTestT0.Add(3*time.Hour))
		s.ProcessBackfills()
		if len(s.Buffer) != 500 {
			t.Fatalf("Buffer count after ProcessBackfills = %d, want unchanged 500", len(s.Buffer))
		}
		if len(s.Backfills) != 1 {
			t.Fatalf("Backfills count = %d, want 1", len(s.Backfills))
		}
	})

	t.Run("one thousand and first queued backfill is dropped", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
		requests := make([]*schedulepb.BackfillRequest, 0, 1001)
		for i := 0; i < 1001; i++ {
			start := schedulerTestT0.Add(time.Duration(i+1) * time.Hour)
			requests = append(requests, &schedulepb.BackfillRequest{
				StartTime:     timestamppb.New(start),
				EndTime:       timestamppb.New(start),
				OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
			})
		}
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: requests}, schedulerTestT0)
		if len(s.Backfills) != 1000 {
			t.Fatalf("Backfills count = %d, want 1000", len(s.Backfills))
		}
		if s.Info.BufferDropped != 1 {
			t.Fatalf("BufferDropped = %d, want 1", s.Info.BufferDropped)
		}
	})
}

func TestSchedulerRemainingActions(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL)
	sched.State.LimitedActions = true
	sched.State.RemainingActions = 2
	s := mustScheduler(t, sched, nil, schedulerTestT0)

	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("first Actions() count = %d, want 1", len(actions))
	}
	if s.Schedule.State.RemainingActions != 1 {
		t.Fatalf("RemainingActions = %d, want 1", s.Schedule.State.RemainingActions)
	}
	if s.ConflictToken != 2 {
		t.Fatalf("ConflictToken = %d, want 2", s.ConflictToken)
	}
	_, describeInfo, _ := s.Describe()
	if len(describeInfo.FutureActionTimes) != 1 {
		t.Fatalf("FutureActionTimes count = %d, want capped count 1", len(describeInfo.FutureActionTimes))
	}
	requireTimestampTimes(t, describeInfo.FutureActionTimes, schedulerTestT0.Add(3*time.Hour))

	s.Started(actions[0], "run-1", through)
	closeStartedAction(s, actions[0], "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
	actions = actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("second Actions() count = %d, want 1", len(actions))
	}
	if s.Schedule.State.RemainingActions != 0 {
		t.Fatalf("RemainingActions = %d, want 0", s.Schedule.State.RemainingActions)
	}
	if s.ConflictToken != 3 {
		t.Fatalf("ConflictToken = %d, want 3", s.ConflictToken)
	}
	_, describeInfo, _ = s.Describe()
	if len(describeInfo.FutureActionTimes) != 0 {
		t.Fatalf("FutureActionTimes count = %d, want capped count 0", len(describeInfo.FutureActionTimes))
	}

	s.Started(actions[0], "run-2", through)
	closeStartedAction(s, actions[0], "run-2", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
	later := schedulerTestT0.Add(3 * time.Hour)
	s.Advance(later)
	if !s.LastProcessed.Equal(later) {
		t.Fatalf("LastProcessed = %s, want skipped-to time %s", s.LastProcessed, later)
	}
	if actions := actionsForTest(t, s); len(actions) != 0 {
		t.Fatalf("Actions() with no remaining actions count = %d, want 0", len(actions))
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count with no remaining actions = %d, want 0", len(s.Buffer))
	}
}

func TestSchedulerPauseOnFailure(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		sched.Policies.PauseOnFailure = true
		s := mustScheduler(t, sched, nil, schedulerTestT0)
		action := startFirstScheduledWorkflow(t, s, "run-1")
		closeStartedAction(s, action, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, nil, &failurepb.Failure{Message: "boom"})

		if !s.Schedule.State.Paused {
			t.Fatalf("schedule is not paused after failure")
		}
		wantNotes := "paused due to workflow failure: " + action.Start.WorkflowId + ": boom"
		if s.Schedule.State.Notes != wantNotes {
			t.Fatalf("notes = %q, want %q", s.Schedule.State.Notes, wantNotes)
		}
		if s.ConflictToken != 2 {
			t.Fatalf("ConflictToken = %d, want 2", s.ConflictToken)
		}
		if s.Info.RecentActions[0].StartWorkflowStatus != enumspb.WORKFLOW_EXECUTION_STATUS_FAILED {
			t.Fatalf("recent status = %v, want FAILED", s.Info.RecentActions[0].StartWorkflowStatus)
		}
	})

	t.Run("timed out", func(t *testing.T) {
		sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		sched.Policies.PauseOnFailure = true
		s := mustScheduler(t, sched, nil, schedulerTestT0)
		action := startFirstScheduledWorkflow(t, s, "run-1")
		closeStartedAction(s, action, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, nil, nil)

		wantNotes := "paused due to workflow timeout: " + action.Start.WorkflowId
		if s.Schedule.State.Notes != wantNotes {
			t.Fatalf("notes = %q, want %q", s.Schedule.State.Notes, wantNotes)
		}
	})

	t.Run("completed does not pause", func(t *testing.T) {
		sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
		sched.Policies.PauseOnFailure = true
		s := mustScheduler(t, sched, nil, schedulerTestT0)
		action := startFirstScheduledWorkflow(t, s, "run-1")
		closeStartedAction(s, action, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, nil, nil)
		if s.Schedule.State.Paused {
			t.Fatalf("schedule paused after completion")
		}
		if s.ConflictToken != 1 {
			t.Fatalf("ConflictToken = %d, want 1", s.ConflictToken)
		}
	})
}

func TestSchedulerCompletionStateOnNextStart(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	result := &commonpb.Payloads{Payloads: []*commonpb.Payload{schedulerTestPayload("result")}}
	failure := &failurepb.Failure{Message: "failure", Source: "test"}

	first := startFirstScheduledWorkflow(t, s, "run-1")
	closeStartedAction(s, first, "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, result, nil)
	if !proto.Equal(s.LastCompletionResult, result) {
		t.Fatalf("LastCompletionResult = %v, want %v", s.LastCompletionResult, result)
	}
	if s.ContinuedFailure != nil {
		t.Fatalf("ContinuedFailure = %v, want nil", s.ContinuedFailure)
	}

	secondTime := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(secondTime)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("second Actions() count = %d, want 1", len(actions))
	}
	if !proto.Equal(actions[0].Start.LastCompletionResult, result) {
		t.Fatalf("second start completion result = %v, want %v", actions[0].Start.LastCompletionResult, result)
	}
	if actions[0].Start.ContinuedFailure != nil {
		t.Fatalf("second start continued failure = %v, want nil", actions[0].Start.ContinuedFailure)
	}

	s.Started(actions[0], "run-2", secondTime)
	closeStartedAction(s, actions[0], "run-2", enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, nil, failure)
	if !proto.Equal(s.LastCompletionResult, result) {
		t.Fatalf("LastCompletionResult after failure = %v, want retained %v", s.LastCompletionResult, result)
	}
	if !proto.Equal(s.ContinuedFailure, failure) {
		t.Fatalf("ContinuedFailure = %v, want %v", s.ContinuedFailure, failure)
	}

	thirdTime := schedulerTestT0.Add(3 * time.Hour)
	s.Advance(thirdTime)
	actions = actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("third Actions() count = %d, want 1", len(actions))
	}
	if !proto.Equal(actions[0].Start.LastCompletionResult, result) {
		t.Fatalf("third start completion result = %v, want %v", actions[0].Start.LastCompletionResult, result)
	}
	if !proto.Equal(actions[0].Start.ContinuedFailure, failure) {
		t.Fatalf("third start continued failure = %v, want %v", actions[0].Start.ContinuedFailure, failure)
	}

	allowTime := thirdTime.Add(time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL}}, allowTime)
	actions = actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("ALLOW_ALL trigger Actions() count = %d, want 1", len(actions))
	}
	if actions[0].Start.LastCompletionResult != nil || actions[0].Start.ContinuedFailure != nil {
		t.Fatalf("explicit ALLOW_ALL start completion state = (%v, %v), want nil/nil", actions[0].Start.LastCompletionResult, actions[0].Start.ContinuedFailure)
	}

	s.Closed(&commonpb.WorkflowExecution{WorkflowId: "unknown", RunId: "unknown"}, enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, nil, &failurepb.Failure{Message: "ignored"})
	if !proto.Equal(s.ContinuedFailure, failure) {
		t.Fatalf("unmatched close changed ContinuedFailure")
	}
}

func TestSchedulerCompletionStateUsesUnresolvedOverlapPolicy(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	result := &commonpb.Payloads{Payloads: []*commonpb.Payload{schedulerTestPayload("result")}}
	failure := &failurepb.Failure{Message: "failure", Source: "test"}

	for i, runID := range []string{"run-1", "run-2"} {
		at := schedulerTestT0.Add(time.Duration(i) * time.Minute)
		s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP}}, at)
		actions := actionsForTest(t, s)
		if len(actions) != 1 {
			t.Fatalf("setup trigger %d Actions() count = %d, want 1", i, len(actions))
		}
		s.Started(actions[0], runID, at)
		if i == 0 {
			closeStartedAction(s, actions[0], runID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, result, nil)
		} else {
			closeStartedAction(s, actions[0], runID, enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, nil, failure)
		}
	}

	unresolvedTime := schedulerTestT0.Add(2 * time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}}, unresolvedTime)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("unresolved trigger Actions() count = %d, want 1", len(actions))
	}
	if !actions[0].Overlapping {
		t.Fatalf("unresolved trigger under ALLOW_ALL is not overlapping")
	}
	if !proto.Equal(actions[0].Start.LastCompletionResult, result) || !proto.Equal(actions[0].Start.ContinuedFailure, failure) {
		t.Fatalf("unresolved ALLOW_ALL start completion state = (%v, %v), want stored (%v, %v)", actions[0].Start.LastCompletionResult, actions[0].Start.ContinuedFailure, result, failure)
	}

	explicitTime := schedulerTestT0.Add(3 * time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL}}, explicitTime)
	actions = actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("explicit trigger Actions() count = %d, want 1", len(actions))
	}
	if actions[0].Start.LastCompletionResult != nil || actions[0].Start.ContinuedFailure != nil {
		t.Fatalf("explicit ALLOW_ALL start completion state = (%v, %v), want nil/nil", actions[0].Start.LastCompletionResult, actions[0].Start.ContinuedFailure)
	}
}

func TestSchedulerUpdate(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	before := proto.Clone(s.Schedule).(*schedulepb.Schedule)
	beforeInfo := proto.Clone(s.Info).(*schedulepb.ScheduleInfo)

	replacement := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
	replacement.GetAction().GetStartWorkflow().WorkflowId = "updated"
	if err := s.Update(replacement, 99, schedulerTestT0.Add(30*time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("Update(stale token) error = %v, want ErrConflict", err)
	}
	if !proto.Equal(s.Schedule, before) || !proto.Equal(s.Info, beforeInfo) || s.ConflictToken != 1 || s.Info.UpdateTime != nil {
		t.Fatalf("stale update changed state")
	}

	updateTime := schedulerTestT0.Add(90 * time.Minute)
	if err := s.Update(replacement, 0, updateTime); err != nil {
		t.Fatalf("Update(zero token) error = %v", err)
	}
	if s.ConflictToken != 2 {
		t.Fatalf("ConflictToken after zero-token update = %d, want 2", s.ConflictToken)
	}
	if !s.Info.UpdateTime.AsTime().Equal(updateTime) {
		t.Fatalf("UpdateTime = %s, want %s", s.Info.UpdateTime.AsTime(), updateTime)
	}
	if got := s.Schedule.GetAction().GetStartWorkflow().WorkflowId; got != "updated" {
		t.Fatalf("workflow id after update = %q, want updated", got)
	}
	if s.Schedule.GetPolicies().GetOverlapPolicy() != enumspb.SCHEDULE_OVERLAP_POLICY_SKIP {
		t.Fatalf("overlap policy after update = %v, want SKIP", s.Schedule.GetPolicies().GetOverlapPolicy())
	}

	replacement2 := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	replacement2.GetAction().GetStartWorkflow().WorkflowId = "updated-again"
	if err := s.Update(replacement2, 2, updateTime); err != nil {
		t.Fatalf("Update(current token) error = %v", err)
	}
	if s.ConflictToken != 3 {
		t.Fatalf("ConflictToken after current-token update = %d, want 3", s.ConflictToken)
	}
	if got := s.Schedule.GetAction().GetStartWorkflow().WorkflowId; got != "updated-again" {
		t.Fatalf("workflow id after second update = %q, want updated-again", got)
	}

	beforeInvalid := proto.Clone(s.Schedule).(*schedulepb.Schedule)
	beforeInvalidInfo := proto.Clone(s.Info).(*schedulepb.ScheduleInfo)
	invalid := proto.Clone(replacement2).(*schedulepb.Schedule)
	invalid.GetAction().GetStartWorkflow().WorkflowType.Name = ""
	if err := s.Update(invalid, 99, updateTime); err == nil || !strings.HasPrefix(err.Error(), "invalid schedule: ") {
		t.Fatalf("Update(invalid, stale token) error = %v, want invalid schedule", err)
	}
	if !proto.Equal(s.Schedule, beforeInvalid) || !proto.Equal(s.Info, beforeInvalidInfo) || s.ConflictToken != 3 {
		t.Fatalf("invalid update changed state")
	}

	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)
	requireBufferedNominalTimes(t, s.Buffer, through)
	if actions := actionsForTest(t, s); len(actions) != 1 {
		t.Fatalf("Actions() after update count = %d, want 1", len(actions))
	}

	_, describeInfo, _ := s.Describe()
	if len(describeInfo.FutureActionTimes) == 0 || !describeInfo.FutureActionTimes[0].AsTime().Equal(schedulerTestT0.Add(3*time.Hour)) {
		t.Fatalf("first future action after update = %v, want %s", describeInfo.FutureActionTimes, schedulerTestT0.Add(3*time.Hour))
	}
}

func TestSchedulerBufferLimit(t *testing.T) {
	spec := &schedulepb.ScheduleSpec{
		Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Second)}},
	}
	s := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL), nil, schedulerTestT0)
	now := schedulerTestT0.Add(1001 * time.Second)
	s.Advance(now)
	if len(s.Buffer) != 1000 {
		t.Fatalf("Buffer count = %d, want 1000", len(s.Buffer))
	}
	if s.Info.BufferDropped != 1 {
		t.Fatalf("BufferDropped = %d, want 1", s.Info.BufferDropped)
	}
}

func TestSchedulerJSONRoundTrip(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL)
	sched.State.LimitedActions = true
	sched.State.RemainingActions = 5
	s := mustScheduler(t, sched, nil, schedulerTestT0)

	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("initial Actions() count = %d, want 1", len(actions))
	}
	result := &commonpb.Payloads{Payloads: []*commonpb.Payload{schedulerTestPayload("result")}}
	s.Started(actions[0], "run-1", through)
	closeStartedAction(s, actions[0], "run-1", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, result, nil)

	actions = actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("second Actions() count = %d, want 1", len(actions))
	}
	failure := &failurepb.Failure{Message: "failure", Source: "test"}
	s.Started(actions[0], "run-2", through)
	closeStartedAction(s, actions[0], "run-2", enumspb.WORKFLOW_EXECUTION_STATUS_FAILED, nil, failure)

	advancedTo := schedulerTestT0.Add(4 * time.Hour)
	s.Advance(advancedTo)
	triggerTime := advancedTo.Add(30*time.Minute + 123456789*time.Nanosecond)
	backfillStart := schedulerTestT0.Add(6 * time.Hour)
	backfillEnd := schedulerTestT0.Add(8 * time.Hour)
	s.Patch(&schedulepb.SchedulePatch{
		TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{},
		BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(backfillStart),
			EndTime:       timestamppb.New(backfillEnd),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER,
		}},
	}, triggerTime)

	data, err := s.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON() error = %v", err)
	}
	var restored Scheduler
	if err := restored.UnmarshalJSON(data); err != nil {
		t.Fatalf("UnmarshalJSON() error = %v", err)
	}

	if restored.Namespace != s.Namespace || restored.ID != s.ID {
		t.Fatalf("restored identity = %s/%s, want %s/%s", restored.Namespace, restored.ID, s.Namespace, s.ID)
	}
	if !restored.LastProcessed.Equal(s.LastProcessed) {
		t.Fatalf("restored LastProcessed = %s, want %s", restored.LastProcessed, s.LastProcessed)
	}
	if restored.ConflictToken != s.ConflictToken {
		t.Fatalf("restored ConflictToken = %d, want %d", restored.ConflictToken, s.ConflictToken)
	}
	if !proto.Equal(restored.Schedule, s.Schedule) {
		t.Fatalf("restored Schedule = %v, want %v", restored.Schedule, s.Schedule)
	}
	if !proto.Equal(restored.Info, s.Info) {
		t.Fatalf("restored Info = %v, want %v", restored.Info, s.Info)
	}
	if !proto.Equal(restored.LastCompletionResult, s.LastCompletionResult) {
		t.Fatalf("restored LastCompletionResult = %v, want %v", restored.LastCompletionResult, s.LastCompletionResult)
	}
	if !proto.Equal(restored.ContinuedFailure, s.ContinuedFailure) {
		t.Fatalf("restored ContinuedFailure = %v, want %v", restored.ContinuedFailure, s.ContinuedFailure)
	}
	if !proto.Equal(restored.spec.Canonical(), s.spec.Canonical()) {
		t.Fatalf("restored compiled spec differs from original")
	}
	if len(restored.Buffer) != len(s.Buffer) {
		t.Fatalf("restored Buffer count = %d, want %d", len(restored.Buffer), len(s.Buffer))
	}
	for i := range s.Buffer {
		got, want := restored.Buffer[i], s.Buffer[i]
		if !got.Nominal.Equal(want.Nominal) || !got.Actual.Equal(want.Actual) || got.OverlapPolicy != want.OverlapPolicy || got.Manual != want.Manual {
			t.Fatalf("restored Buffer[%d] = %+v, want %+v", i, got, want)
		}
	}
	requireBackfills(t, restored.Backfills, s.Backfills...)
	requireBackfills(t, restored.Backfills, Backfill{
		After:         backfillStart.Add(-time.Millisecond),
		End:           backfillEnd,
		OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER,
	})

	behaviorTime := schedulerTestT0.Add(5 * time.Hour)
	s.Advance(behaviorTime)
	restored.Advance(behaviorTime)
	if len(restored.Buffer) != len(s.Buffer) {
		t.Fatalf("post-restore Buffer count = %d, want %d", len(restored.Buffer), len(s.Buffer))
	}
	originalActions := actionsForTest(t, s)
	restoredActions := actionsForTest(t, &restored)
	if len(restoredActions) != len(originalActions) {
		t.Fatalf("post-restore Actions count = %d, want %d", len(restoredActions), len(originalActions))
	}
	for i := range originalActions {
		if restoredActions[i].Kind != originalActions[i].Kind || restoredActions[i].Overlapping != originalActions[i].Overlapping {
			t.Fatalf("post-restore action %d = %+v, want kind/overlap of %+v", i, restoredActions[i], originalActions[i])
		}
		if !proto.Equal(restoredActions[i].Start, originalActions[i].Start) {
			t.Fatalf("post-restore start %d = %v, want %v", i, restoredActions[i].Start, originalActions[i].Start)
		}
		if !restoredActions[i].Buffered.Nominal.Equal(originalActions[i].Buffered.Nominal) ||
			!restoredActions[i].Buffered.Actual.Equal(originalActions[i].Buffered.Actual) {
			t.Fatalf("post-restore buffered start %d = %+v, want %+v", i, restoredActions[i].Buffered, originalActions[i].Buffered)
		}
	}
}

func TestSchedulerJSONRejectsSpecThatNoLongerCompiles(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	data, err := s.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON() error = %v", err)
	}

	badSchedule := proto.Clone(s.Schedule).(*schedulepb.Schedule)
	badSchedule.Spec.Interval[0].Interval = durationpb.New(0)
	badScheduleJSON, err := protojson.Marshal(badSchedule)
	if err != nil {
		t.Fatalf("protojson.Marshal() error = %v", err)
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(data, &outer); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	outer["schedule"] = badScheduleJSON
	badData, err := json.Marshal(outer)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var restored Scheduler
	if err := restored.UnmarshalJSON(badData); err == nil {
		t.Fatalf("UnmarshalJSON() with invalid stored spec succeeded, want error")
	}
}

func TestSchedulerDescribeAndListInfo(t *testing.T) {
	spec := schedulerHourlySpec()
	spec.TimezoneName = "UTC"
	spec.TimezoneData = testUTCTimezoneData()
	sched := schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	s := mustScheduler(t, sched, nil, schedulerTestT0)

	through := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(through)
	s.Patch(&schedulepb.SchedulePatch{Pause: "describe notes"}, through)
	described, info, token := s.Describe()
	if !proto.Equal(described, s.Schedule) {
		t.Fatalf("Describe schedule = %v, want %v", described, s.Schedule)
	}
	if info.BufferSize != 2 {
		t.Fatalf("Describe BufferSize = %d, want 2", info.BufferSize)
	}
	if s.Info.BufferSize != 0 {
		t.Fatalf("state BufferSize = %d, want it left empty", s.Info.BufferSize)
	}
	wantFuture := make([]time.Time, 0, 10)
	for i := 3; i <= 12; i++ {
		wantFuture = append(wantFuture, schedulerTestT0.Add(time.Duration(i)*time.Hour))
	}
	requireTimestampTimes(t, info.FutureActionTimes, wantFuture...)
	if len(s.Info.FutureActionTimes) != 0 {
		t.Fatalf("state FutureActionTimes count = %d, want it left empty", len(s.Info.FutureActionTimes))
	}
	if binary.BigEndian.Uint64(token) != uint64(s.ConflictToken) {
		t.Fatalf("conflict token = %d, want %d", binary.BigEndian.Uint64(token), s.ConflictToken)
	}

	list := s.ListInfo()
	if len(list.Spec.TimezoneData) != 0 {
		t.Fatalf("ListInfo TimezoneData length = %d, want 0", len(list.Spec.TimezoneData))
	}
	if len(s.Schedule.Spec.TimezoneData) == 0 {
		t.Fatalf("state TimezoneData was cleared")
	}
	if !proto.Equal(list.WorkflowType, s.Schedule.GetAction().GetStartWorkflow().WorkflowType) {
		t.Fatalf("ListInfo workflow type = %v, want %v", list.WorkflowType, s.Schedule.GetAction().GetStartWorkflow().WorkflowType)
	}
	if list.Notes != "describe notes" || !list.Paused {
		t.Fatalf("ListInfo notes/paused = %q/%v, want describe notes/true", list.Notes, list.Paused)
	}
	requireTimestampTimes(t, list.FutureActionTimes, wantFuture[:5]...)

	originalWorkflowID := s.Schedule.GetAction().GetStartWorkflow().WorkflowId
	described.GetAction().GetStartWorkflow().WorkflowId = "mutated"
	info.ActionCount = 999
	info.FutureActionTimes[0] = timestamppb.New(schedulerTestT0)
	list.Spec.Interval[0].Interval = durationpb.New(time.Minute)
	list.WorkflowType.Name = "mutated"
	if s.Schedule.GetAction().GetStartWorkflow().WorkflowId != originalWorkflowID {
		t.Fatalf("mutating Describe schedule changed state")
	}
	if s.Info.ActionCount != 0 {
		t.Fatalf("mutating Describe info changed state")
	}
	if s.Schedule.GetAction().GetStartWorkflow().WorkflowType.Name != "test-workflow" {
		t.Fatalf("mutating ListInfo workflow type changed state")
	}
	if s.Schedule.Spec.Interval[0].Interval.AsDuration() != time.Hour {
		t.Fatalf("mutating ListInfo spec changed state")
	}
}

func TestSchedulerRecentActionLimitsInListInfo(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	runIDs := []string{"run-1", "run-2", "run-3", "run-4", "run-5", "run-6", "run-7", "run-8", "run-9", "run-10", "run-11"}
	for i, runID := range runIDs {
		at := schedulerTestT0.Add(time.Duration(i+1) * time.Minute)
		s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}}, at)
		actions := actionsForTest(t, s)
		if len(actions) != 1 {
			t.Fatalf("trigger %d Actions() count = %d, want 1", i, len(actions))
		}
		s.Started(actions[0], runID, at)
	}

	if len(s.Info.RecentActions) != 10 {
		t.Fatalf("RecentActions count = %d, want cap 10", len(s.Info.RecentActions))
	}
	if got := s.Info.RecentActions[0].StartWorkflowResult.RunId; got != "run-2" {
		t.Fatalf("oldest retained recent run = %q, want run-2", got)
	}
	if got := s.Info.RecentActions[9].StartWorkflowResult.RunId; got != "run-11" {
		t.Fatalf("newest recent run = %q, want run-11", got)
	}

	list := s.ListInfo()
	if len(list.RecentActions) != 5 {
		t.Fatalf("ListInfo RecentActions count = %d, want 5", len(list.RecentActions))
	}
	if got := list.RecentActions[0].StartWorkflowResult.RunId; got != "run-7" {
		t.Fatalf("first ListInfo recent run = %q, want run-7", got)
	}
	if got := list.RecentActions[4].StartWorkflowResult.RunId; got != "run-11" {
		t.Fatalf("last ListInfo recent run = %q, want run-11", got)
	}
	list.RecentActions[0].StartWorkflowResult.RunId = "mutated"
	if s.Info.RecentActions[5].StartWorkflowResult.RunId != "run-7" {
		t.Fatalf("mutating ListInfo recent actions changed state")
	}
}

func TestSchedulerNextWakeup(t *testing.T) {
	now := schedulerTestT0.Add(15 * time.Minute)
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	next := s.Advance(now)
	if want := schedulerTestT0.Add(time.Hour); !next.Equal(want) || !s.NextWakeup(now, next).Equal(want) {
		t.Fatalf("Advance() = %s, NextWakeup() = %s, want %s", next, s.NextWakeup(now, next), want)
	}
	next = s.Advance(schedulerTestT0.Add(time.Hour))
	if want := schedulerTestT0.Add(2 * time.Hour); !s.NextWakeup(now, next).Equal(want) {
		t.Fatalf("NextWakeup() after advance = %s, want %s", s.NextWakeup(now, next), want)
	}

	paused := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	paused.Patch(&schedulepb.SchedulePatch{Pause: "paused"}, schedulerTestT0)
	if got := paused.NextWakeup(now, paused.Advance(now)); !got.IsZero() {
		t.Fatalf("paused NextWakeup() = %s, want zero", got)
	}

	// Out of actions, and past the end time: nothing more to do, so the
	// schedule wakes when retention ends it, 7 days after its creation.
	retained := schedulerTestT0.Add(7 * 24 * time.Hour)
	limitedSchedule := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
	limitedSchedule.State.LimitedActions = true
	limitedSchedule.State.RemainingActions = 0
	limited := mustScheduler(t, limitedSchedule, nil, schedulerTestT0)
	if got := limited.NextWakeup(now, limited.Advance(now)); !got.Equal(retained) {
		t.Fatalf("out-of-actions NextWakeup() = %s, want retention expiration %s", got, retained)
	}

	withBackfill := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	withBackfill.Patch(&schedulepb.SchedulePatch{
		Pause: "paused",
		BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime: timestamppb.New(schedulerTestT0.Add(time.Hour)),
			EndTime:   timestamppb.New(schedulerTestT0.Add(2 * time.Hour)),
		}},
	}, schedulerTestT0)
	if want, got := now.Add(time.Second), withBackfill.NextWakeup(now, withBackfill.Advance(now)); !got.Equal(want) {
		t.Fatalf("ALLOW_ALL backfill NextWakeup() = %s, want %s", got, want)
	}

	spec := schedulerHourlySpec()
	spec.EndTime = timestamppb.New(schedulerTestT0.Add(-time.Hour))
	ended := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	next = ended.Advance(now)
	if !next.IsZero() {
		t.Fatalf("Advance() with end in past = %s, want zero", next)
	}
	if got := ended.NextWakeup(now, next); !got.Equal(retained) {
		t.Fatalf("NextWakeup() with end in past = %s, want retention expiration %s", got, retained)
	}
}

func TestSchedulerRetentionExpiration(t *testing.T) {
	now := schedulerTestT0.Add(15 * time.Minute)
	spec := schedulerHourlySpec()
	spec.EndTime = timestamppb.New(schedulerTestT0.Add(2 * time.Hour))

	// Still has action times: no retention.
	s := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	if got := s.RetentionExpiration(s.Advance(now)); !got.IsZero() {
		t.Fatalf("RetentionExpiration() with action times left = %s, want zero", got)
	}

	// After the last action, retention runs from the last action's actual
	// time.
	through := schedulerTestT0.Add(2 * time.Hour)
	next := s.Advance(through)
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("Actions() count = %d, want 1", len(actions))
	}
	startedAt := through.Add(3 * time.Second)
	s.Started(actions[0], "run-1", startedAt)
	if want, got := startedAt.Add(7*24*time.Hour), s.RetentionExpiration(next); !got.Equal(want) {
		t.Fatalf("RetentionExpiration() after the last action = %s, want %s", got, want)
	}

	// A later update moves it.
	updated := through.Add(time.Hour)
	if err := s.Update(schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), 0, updated); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if want, got := updated.Add(7*24*time.Hour), s.RetentionExpiration(s.Advance(updated)); !got.Equal(want) {
		t.Fatalf("RetentionExpiration() after update = %s, want %s", got, want)
	}

	// Paused: never.
	s.Patch(&schedulepb.SchedulePatch{Pause: "paused"}, updated)
	if got := s.RetentionExpiration(time.Time{}); !got.IsZero() {
		t.Fatalf("paused RetentionExpiration() = %s, want zero", got)
	}

	// An ALLOW_ALL backfill going on: never.
	s.Patch(&schedulepb.SchedulePatch{
		Unpause: "go",
		BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(schedulerTestT0),
			EndTime:       timestamppb.New(through),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}},
	}, updated)
	if got := s.RetentionExpiration(time.Time{}); !got.IsZero() {
		t.Fatalf("RetentionExpiration() during ALLOW_ALL backfill = %s, want zero", got)
	}

	// Out of actions: retention although action times remain.
	limitedSchedule := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
	limitedSchedule.State.LimitedActions = true
	limited := mustScheduler(t, limitedSchedule, nil, schedulerTestT0)
	next = limited.Advance(now)
	if next.IsZero() {
		t.Fatalf("Advance() = zero, want the next hourly time")
	}
	if want, got := schedulerTestT0.Add(7*24*time.Hour), limited.RetentionExpiration(next); !got.Equal(want) {
		t.Fatalf("out-of-actions RetentionExpiration() = %s, want %s", got, want)
	}
}

func TestSchedulerDoesNotModifyInput(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
	beforeNew := proto.Clone(sched).(*schedulepb.Schedule)
	patch := &schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}}
	s := mustScheduler(t, sched, patch, schedulerTestT0)
	if !proto.Equal(sched, beforeNew) {
		t.Fatalf("New modified its schedule input: got %v, want %v", sched, beforeNew)
	}
	if len(s.Buffer) != 1 || !s.Buffer[0].Manual || !s.Buffer[0].Nominal.Equal(schedulerTestT0) {
		t.Fatalf("initial patch was not applied: buffer = %+v", s.Buffer)
	}

	replacement := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	beforeUpdate := proto.Clone(replacement).(*schedulepb.Schedule)
	if err := s.Update(replacement, 0, schedulerTestT0.Add(time.Minute)); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if !proto.Equal(replacement, beforeUpdate) {
		t.Fatalf("Update modified its schedule input: got %v, want %v", replacement, beforeUpdate)
	}
}

// As on a server, a missed time does not move LastProcessed, so the next
// turn finds it again and counts it again.
func TestSchedulerAdvanceLastProcessedSkipsMissedStarts(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	sched.Policies.CatchupWindow = durationpb.New(30 * time.Minute)
	s := mustScheduler(t, sched, nil, schedulerTestT0)

	now := schedulerTestT0.Add(3*time.Hour + 45*time.Minute)
	if next := s.Advance(now); !next.Equal(schedulerTestT0.Add(4 * time.Hour)) {
		t.Fatalf("Advance() = %s, want the first time after now", next)
	}
	if s.Info.MissedCatchupWindow != 3 {
		t.Fatalf("MissedCatchupWindow = %d, want 3", s.Info.MissedCatchupWindow)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
	if !s.LastProcessed.Equal(schedulerTestT0) {
		t.Fatalf("LastProcessed = %s, want unchanged %s", s.LastProcessed, schedulerTestT0)
	}

	fourth := schedulerTestT0.Add(4 * time.Hour)
	s.Advance(fourth)
	requireBufferedNominalTimes(t, s.Buffer, fourth)
	if s.Info.MissedCatchupWindow != 6 {
		t.Fatalf("MissedCatchupWindow after second advance = %d, want 6", s.Info.MissedCatchupWindow)
	}
	if !s.LastProcessed.Equal(fourth) {
		t.Fatalf("LastProcessed after second advance = %s, want %s", s.LastProcessed, fourth)
	}
}

func TestSchedulerAdvanceDropsPreUpdateTimes(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	updateTime := schedulerTestT0.Add(90 * time.Minute)
	if err := s.Update(schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), 0, updateTime); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	_, info, _ := s.Describe()
	if len(info.FutureActionTimes) != 10 {
		t.Fatalf("FutureActionTimes count = %d, want 10", len(info.FutureActionTimes))
	}
	if want := schedulerTestT0.Add(2 * time.Hour); !info.FutureActionTimes[0].AsTime().Equal(want) {
		t.Fatalf("first future action = %s, want %s", info.FutureActionTimes[0].AsTime(), want)
	}

	through := schedulerTestT0.Add(105 * time.Minute)
	s.Advance(through)
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
	if s.Info.MissedCatchupWindow != 0 {
		t.Fatalf("MissedCatchupWindow = %d, want 0", s.Info.MissedCatchupWindow)
	}
	if !s.LastProcessed.Equal(schedulerTestT0) {
		t.Fatalf("LastProcessed = %s, want unchanged %s (a dropped time does not move it)", s.LastProcessed, schedulerTestT0)
	}

	second := schedulerTestT0.Add(2 * time.Hour)
	s.Advance(second)
	requireBufferedNominalTimes(t, s.Buffer, second)
	if !s.LastProcessed.Equal(second) {
		t.Fatalf("LastProcessed after second advance = %s, want %s", s.LastProcessed, second)
	}
}

func TestSchedulerAdvanceBeforeLastProcessedIsEmpty(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	lastProcessed := s.LastProcessed
	s.Advance(lastProcessed.Add(-time.Hour))
	if !s.LastProcessed.Equal(lastProcessed) {
		t.Fatalf("LastProcessed = %s, want unchanged %s", s.LastProcessed, lastProcessed)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
}

func TestSchedulerAdvanceKeepsFutureJitteredStart(t *testing.T) {
	spec := schedulerHourlySpec()
	spec.Jitter = durationpb.New(30 * time.Minute)
	s := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)

	compiled := mustCompile(t, spec)
	nominal, actual, ok := compiled.Next(schedulerTestT0, "ns-id-sched")
	if !ok {
		t.Fatalf("test spec has no first action")
	}
	if want := schedulerTestT0.Add(time.Hour); !nominal.Equal(want) || !actual.After(nominal.Add(time.Second)) {
		t.Fatalf("first jittered time = (%s, %s), want nominal %s and jitter over a second", nominal, actual, want)
	}

	if got := s.NextWakeup(schedulerTestT0, s.Advance(schedulerTestT0)); !got.Equal(actual) {
		t.Fatalf("NextWakeup() = %s, want jittered actual time %s", got, actual)
	}

	early := nominal.Add(actual.Sub(nominal) / 2)
	if next := s.Advance(early); !next.Equal(actual) {
		t.Fatalf("Advance() between nominal and actual = %s, want %s", next, actual)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count before actual time = %d, want 0", len(s.Buffer))
	}
	if !s.LastProcessed.Equal(schedulerTestT0) {
		t.Fatalf("LastProcessed before actual time = %s, want unchanged %s", s.LastProcessed, schedulerTestT0)
	}

	s.Advance(actual)
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count at actual time = %d, want 1", len(s.Buffer))
	}
	if !s.Buffer[0].Nominal.Equal(nominal) || !s.Buffer[0].Actual.Equal(actual) {
		t.Fatalf("buffered times = (%s, %s), want (%s, %s)", s.Buffer[0].Nominal, s.Buffer[0].Actual, nominal, actual)
	}
	if !s.LastProcessed.Equal(actual) {
		t.Fatalf("LastProcessed at actual time = %s, want %s", s.LastProcessed, actual)
	}
}

// Jitter is capped below the gap to the following nominal time, so walking
// from one actual time to the next never skips a nominal time.
func TestSchedulerAdvanceKeepsEveryNominalUnderCappedJitter(t *testing.T) {
	spec := &schedulepb.ScheduleSpec{
		Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Minute)}},
		Jitter:   durationpb.New(30 * time.Minute),
	}
	base := time.Date(2026, 1, 4, 4, 13, 0, 0, time.UTC)
	s := mustScheduler(t, schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, base)

	// Each actual time is before the following minute, so the last
	// millisecond before base+60m covers the first 59 minutes exactly.
	s.Advance(base.Add(time.Hour - time.Millisecond))
	want := make([]time.Time, 0, 59)
	for i := 1; i <= 59; i++ {
		want = append(want, base.Add(time.Duration(i)*time.Minute))
	}
	requireBufferedNominalTimes(t, s.Buffer, want...)
	for _, start := range s.Buffer {
		if jitter := start.Actual.Sub(start.Nominal); jitter < 0 || jitter >= time.Minute {
			t.Fatalf("jitter of %s = %s, want within [0, 1m)", start.Nominal, jitter)
		}
	}
}

func TestSchedulerUsesJitterSeedAndNominalWorkflowID(t *testing.T) {
	spec := schedulerHourlySpec()
	spec.Jitter = durationpb.New(30 * time.Minute)
	sched := schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL)
	s := mustScheduler(t, sched, nil, schedulerTestT0)

	compiled := mustCompile(t, spec)
	// The seed is the namespace ID and the schedule ID, as on a server.
	nominal, actual, ok := compiled.Next(schedulerTestT0, "ns-id-sched")
	if !ok {
		t.Fatalf("test spec has no first action")
	}
	if actual.Equal(nominal) {
		t.Fatalf("test jitter did not change the first actual time")
	}

	s.Advance(schedulerTestT0.Add(2 * time.Hour))
	if len(s.Buffer) == 0 {
		t.Fatalf("Buffer is empty, want jittered start")
	}
	if !s.Buffer[0].Nominal.Equal(nominal) || !s.Buffer[0].Actual.Equal(actual) {
		t.Fatalf("buffered times = (%s, %s), want (%s, %s)", s.Buffer[0].Nominal, s.Buffer[0].Actual, nominal, actual)
	}
	actions := actionsForTest(t, s)
	if len(actions) != 1 {
		t.Fatalf("Actions() count = %d, want 1", len(actions))
	}
	wantID := schedulerWorkflowID("wf", nominal)
	if actions[0].Start.WorkflowId != wantID {
		t.Fatalf("workflow id = %q, want nominal-time id %q", actions[0].Start.WorkflowId, wantID)
	}
}

func TestSchedulerActionsAgainAfterPausedScheduledStart(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
	scheduled := schedulerTestT0.Add(time.Hour)
	s.Advance(scheduled)
	s.Patch(&schedulepb.SchedulePatch{Pause: "paused"}, scheduled)
	triggerTime := scheduled.Add(time.Minute)
	s.Patch(&schedulepb.SchedulePatch{TriggerImmediately: &schedulepb.TriggerImmediatelyRequest{}}, triggerTime)

	actions, again := s.Actions()
	if !again {
		t.Fatalf("first Actions() again = false, want true")
	}
	if len(actions) != 1 || actions[0].Kind != ActionStart {
		t.Fatalf("first Actions() = %v, want one start", actions)
	}
	if !actions[0].Buffered.Manual || !actions[0].Buffered.Nominal.Equal(triggerTime) {
		t.Fatalf("first start = %+v, want manual trigger at %s", actions[0].Buffered, triggerTime)
	}
	if !actions[0].Overlapping {
		t.Fatalf("trigger start is not marked overlapping")
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count after first pass = %d, want 0", len(s.Buffer))
	}

	actions, again = s.Actions()
	if again {
		t.Fatalf("second Actions() again = true, want false")
	}
	if actions != nil {
		t.Fatalf("second Actions() = %v, want nil", actions)
	}
}

func TestSchedulerStoresCanonicalSpec(t *testing.T) {
	spec := &schedulepb.ScheduleSpec{CronString: []string{"@every 1h"}}
	sched := schedulerTestScheduleForSpec(spec, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP)
	s := mustScheduler(t, sched, nil, schedulerTestT0)
	if len(s.Schedule.Spec.CronString) != 0 {
		t.Fatalf("canonical spec retains cron_string: %v", s.Schedule.Spec.CronString)
	}
	if len(s.Schedule.Spec.Interval) != 1 || s.Schedule.Spec.Interval[0].Interval.AsDuration() != time.Hour {
		t.Fatalf("canonical interval = %v, want one hourly interval", s.Schedule.Spec.Interval)
	}
	if len(spec.CronString) != 1 {
		t.Fatalf("input spec was canonicalized in place")
	}
}

func TestSchedulerActionsWithoutStartWorkflowClearsBuffer(t *testing.T) {
	s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	nominal := schedulerTestT0.Add(time.Hour)
	s.Advance(nominal)
	if len(s.Buffer) != 1 {
		t.Fatalf("Buffer count before corruption = %d, want 1", len(s.Buffer))
	}
	s.Schedule.Action = nil
	if actions := actionsForTest(t, s); actions != nil {
		t.Fatalf("Actions() = %v, want nil", actions)
	}
	if len(s.Buffer) != 0 {
		t.Fatalf("Buffer count = %d, want 0", len(s.Buffer))
	}
}

func TestSchedulerBackfillAfterWatermark(t *testing.T) {
	t.Run("sub-millisecond start uses the patch watermark", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
		start := schedulerTestT0.Add(time.Hour + 500*time.Microsecond)
		end := schedulerTestT0.Add(2 * time.Hour)
		now := schedulerTestT0.Add(10 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(start),
			EndTime:       timestamppb.New(end),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}}}, now)
		requireBackfills(t, s.Backfills, Backfill{
			After:         start.Add(-time.Millisecond),
			End:           end,
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		})
		s.ProcessBackfills()
		requireBufferedNominalTimes(t, s.Buffer,
			schedulerTestT0.Add(time.Hour),
			schedulerTestT0.Add(2*time.Hour),
		)
	})

	t.Run("later millisecond start excludes earlier actual time", func(t *testing.T) {
		s := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), nil, schedulerTestT0)
		start := schedulerTestT0.Add(time.Hour + 2*time.Millisecond)
		end := schedulerTestT0.Add(2 * time.Hour)
		now := schedulerTestT0.Add(10 * time.Hour)
		s.Patch(&schedulepb.SchedulePatch{BackfillRequest: []*schedulepb.BackfillRequest{{
			StartTime:     timestamppb.New(start),
			EndTime:       timestamppb.New(end),
			OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL,
		}}}, now)
		s.ProcessBackfills()
		requireBufferedNominalTimes(t, s.Buffer, end)
	})
}

func TestDecodeConflictToken(t *testing.T) {
	if got := DecodeConflictToken(nil); got != 0 {
		t.Fatalf("DecodeConflictToken(nil) = %d, want 0", got)
	}
	if got := DecodeConflictToken([]byte{1, 2, 3, 4, 5, 6, 7}); got != 0 {
		t.Fatalf("DecodeConflictToken(7 bytes) = %d, want 0", got)
	}
	eight := schedulerToken(0x0102030405060708)
	if got := DecodeConflictToken(eight); got != 0x0102030405060708 {
		t.Fatalf("DecodeConflictToken(8 bytes) = %#x, want %#x", got, int64(0x0102030405060708))
	}
	nine := append(append([]byte{}, eight...), 0xff)
	if got := DecodeConflictToken(nine); got != 0x0102030405060708 {
		t.Fatalf("DecodeConflictToken(9 bytes) = %#x, want first 8 bytes %#x", got, int64(0x0102030405060708))
	}

	scheduler := mustScheduler(t, schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_SKIP), nil, schedulerTestT0)
	if got := DecodeConflictToken(scheduler.ConflictTokenBytes()); got != scheduler.ConflictToken {
		t.Fatalf("DecodeConflictToken(ConflictTokenBytes()) = %d, want %d", got, scheduler.ConflictToken)
	}
}

// As on a server, Describe shows the default overlap policy and catchup
// window, and a catchup window raised to the minimum.
func TestSchedulerDescribeShowsPolicyDefaults(t *testing.T) {
	sched := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED)
	sched.Policies = nil
	s := mustScheduler(t, sched, nil, schedulerTestT0)
	described, _, _ := s.Describe()
	if got := described.GetPolicies().GetOverlapPolicy(); got != enumspb.SCHEDULE_OVERLAP_POLICY_SKIP {
		t.Fatalf("overlap policy = %v, want SKIP", got)
	}
	if got := described.GetPolicies().GetCatchupWindow().AsDuration(); got != 365*24*time.Hour {
		t.Fatalf("catchup window = %s, want 365 days", got)
	}

	short := schedulerTestSchedule(enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL)
	short.Policies.CatchupWindow = durationpb.New(time.Second)
	if err := s.Update(short, 0, schedulerTestT0.Add(time.Minute)); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	described, _, _ = s.Describe()
	if got := described.GetPolicies().GetOverlapPolicy(); got != enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL {
		t.Fatalf("overlap policy after update = %v, want BUFFER_ALL", got)
	}
	if got := described.GetPolicies().GetCatchupWindow().AsDuration(); got != 10*time.Second {
		t.Fatalf("catchup window after update = %s, want the 10 second minimum", got)
	}
}
