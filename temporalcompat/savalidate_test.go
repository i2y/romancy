package temporalcompat_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/operatorservice/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/temporalcompat"
)

// typedSAPayload encodes a search attribute value as the Go SDK's typed
// search attributes do: the default converter's payload with the type in the
// "type" metadata key.
func typedSAPayload(t *testing.T, value any, typ enumspb.IndexedValueType) *commonpb.Payload {
	t.Helper()
	payload, err := converter.GetDefaultDataConverter().ToPayload(value)
	if err != nil {
		t.Fatalf("encode %v: %v", value, err)
	}
	if payload.Metadata == nil {
		payload.Metadata = map[string][]byte{}
	}
	payload.Metadata["type"] = []byte(typ.String())
	return payload
}

func searchAttributesOf(fields map[string]*commonpb.Payload) *commonpb.SearchAttributes {
	return &commonpb.SearchAttributes{IndexedFields: fields}
}

func oneSearchAttribute(name string, payload *commonpb.Payload) *commonpb.SearchAttributes {
	return searchAttributesOf(map[string]*commonpb.Payload{name: payload})
}

func addSA(t *testing.T, e *env, attrs map[string]enumspb.IndexedValueType) {
	t.Helper()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	_, err := e.client.OperatorService().AddSearchAttributes(ctx, &operatorservice.AddSearchAttributesRequest{
		Namespace: temporalcompat.Namespace, SearchAttributes: attrs,
	})
	if err != nil {
		t.Fatalf("add search attributes: %v", err)
	}
}

func removeSA(t *testing.T, e *env, names ...string) {
	t.Helper()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	_, err := e.client.OperatorService().RemoveSearchAttributes(ctx, &operatorservice.RemoveSearchAttributesRequest{
		Namespace: temporalcompat.Namespace, SearchAttributes: names,
	})
	if err != nil {
		t.Fatalf("remove search attributes: %v", err)
	}
}

func TestSearchAttributeNameTypeAndValueValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()

	bulkTypes := map[string]enumspb.IndexedValueType{}
	bulkFields := map[string]*commonpb.Payload{}
	for i := range 101 {
		name := fmt.Sprintf("Bulk%03d", i)
		bulkTypes[name] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
		bulkFields[name] = typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD)
	}
	addSA(t, e, bulkTypes)

	keyword := func(v string) *commonpb.Payload { return typedSAPayload(t, v, enumspb.INDEXED_VALUE_TYPE_KEYWORD) }
	cases := []struct {
		name   string
		fields map[string]*commonpb.Payload
		want   string
	}{
		{"unknown name", map[string]*commonpb.Payload{"MissingField": keyword("x")},
			"Namespace default has no mapping defined for search attribute MissingField"},
		{"system name", map[string]*commonpb.Payload{"WorkflowId": keyword("x")},
			"WorkflowId attribute can't be set in SearchAttributes"},
		{"internal predefined name", map[string]*commonpb.Payload{"TemporalWorkerDeployment": keyword("x")},
			"TemporalWorkerDeployment attribute can't be set in SearchAttributes"},
		{"wrong value type", map[string]*commonpb.Payload{"CustomIntField": typedSAPayload(t, "not-an-int", enumspb.INDEXED_VALUE_TYPE_INT)},
			"invalid value for search attribute CustomIntField of type Int: not-an-int"},
		{"over the number-of-keys limit", bulkFields,
			"number of search attributes 101 exceeds limit 100"},
	}
	for i, tc := range cases {
		req := startRequest(fmt.Sprintf("sa-invalid-%d", i))
		req.SearchAttributes = searchAttributesOf(tc.fields)
		_, err := ws.StartWorkflowExecution(ctx, req)
		requireInvalidArgumentMessage(t, tc.name, err, tc.want)
	}
}

func TestSearchAttributeRuntimeRegistrationValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(15 * time.Second)
	defer cancel()

	addSA(t, e, map[string]enumspb.IndexedValueType{"RuntimeKeyword": enumspb.INDEXED_VALUE_TYPE_KEYWORD})
	req := startRequest("sa-runtime-added")
	req.SearchAttributes = oneSearchAttribute("RuntimeKeyword", typedSAPayload(t, "accepted", enumspb.INDEXED_VALUE_TYPE_KEYWORD))
	if _, err := ws.StartWorkflowExecution(ctx, req); err != nil {
		t.Fatalf("start with a runtime search attribute: %v", err)
	}

	removeSA(t, e, "RuntimeKeyword")
	req = startRequest("sa-runtime-removed")
	req.SearchAttributes = oneSearchAttribute("RuntimeKeyword", typedSAPayload(t, "refused", enumspb.INDEXED_VALUE_TYPE_KEYWORD))
	_, err := ws.StartWorkflowExecution(ctx, req)
	requireInvalidArgumentMessage(t, "removed runtime search attribute", err,
		"Namespace default has no mapping defined for search attribute RuntimeKeyword")
}

// validSASchedule is a paused schedule whose action is valid but whose start
// time is tomorrow; it does no work during these tests.
func validSASchedule(t *testing.T) *schedulepb.Schedule {
	t.Helper()
	tomorrow := time.Now().Add(24 * time.Hour)
	return &schedulepb.Schedule{
		Spec: &schedulepb.ScheduleSpec{
			Interval:  []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
			StartTime: timestamppb.New(tomorrow),
			EndTime:   timestamppb.New(tomorrow.Add(time.Hour)),
		},
		Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
			WorkflowId:   "sa-scheduled-workflow",
			WorkflowType: &commonpb.WorkflowType{Name: "never-runs"},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: idleTaskQueue},
			Input:        mustPayloads(t, "x"),
		}}},
		State: &schedulepb.ScheduleState{Paused: true},
	}
}

func createSAscheduleRequest(t *testing.T, id string) *workflowservice.CreateScheduleRequest {
	t.Helper()
	return &workflowservice.CreateScheduleRequest{
		Namespace: temporalcompat.Namespace, ScheduleId: id, Schedule: validSASchedule(t), RequestId: uuid.NewString(),
	}
}

func TestSearchAttributeValidationOnEveryRequest(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(30 * time.Second)
	defer cancel()

	keyword := func(v string) *commonpb.Payload { return typedSAPayload(t, v, enumspb.INDEXED_VALUE_TYPE_KEYWORD) }
	bulkTypes := map[string]enumspb.IndexedValueType{}
	bulkFields := map[string]*commonpb.Payload{}
	for i := range 101 {
		name := fmt.Sprintf("BulkEvery%03d", i)
		bulkTypes[name] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
		bulkFields[name] = typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD)
	}
	addSA(t, e, bulkTypes)

	cases := []struct {
		name          string
		attributes    func() *commonpb.SearchAttributes
		want          string
		wantCreateOwn string
	}{
		{"unknown name", func() *commonpb.SearchAttributes {
			return oneSearchAttribute("MissingField", keyword("x"))
		}, "Namespace default has no mapping defined for search attribute MissingField", ""},
		{"system name", func() *commonpb.SearchAttributes {
			return oneSearchAttribute("WorkflowId", keyword("x"))
		}, "WorkflowId attribute can't be set in SearchAttributes", ""},
		{"internal predefined name", func() *commonpb.SearchAttributes {
			return oneSearchAttribute("TemporalWorkerDeployment", keyword("x"))
		}, "TemporalWorkerDeployment attribute can't be set in SearchAttributes", ""},
		{"wrong value type", func() *commonpb.SearchAttributes {
			return oneSearchAttribute("CustomIntField", typedSAPayload(t, "not-an-int", enumspb.INDEXED_VALUE_TYPE_INT))
		}, "invalid value for search attribute CustomIntField of type Int: not-an-int", ""},
		{"over the number-of-keys limit", func() *commonpb.SearchAttributes {
			fields := make(map[string]*commonpb.Payload, len(bulkFields))
			for name, payload := range bulkFields {
				fields[name] = payload
			}
			return searchAttributesOf(fields)
		}, "number of search attributes 101 exceeds limit 100", "number of search attributes 102 exceeds limit 100"},
	}

	// A valid schedule exists for the two UpdateSchedule positions.
	create := createSAscheduleRequest(t, "sa-schedule-update")
	if _, err := ws.CreateSchedule(ctx, create); err != nil {
		t.Fatalf("create valid schedule: %v", err)
	}

	for _, tc := range cases {
		safeName := strings.ReplaceAll(tc.name, " ", "-")
		bad := tc.attributes

		// SignalWithStartWorkflowExecution.
		sig := &workflowservice.SignalWithStartWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace, WorkflowId: "sa-signal-" + safeName, SignalName: "go",
			WorkflowType: &commonpb.WorkflowType{Name: "never-runs"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
			RequestId: uuid.NewString(), SearchAttributes: bad(),
		}
		_, err := ws.SignalWithStartWorkflowExecution(ctx, sig)
		requireInvalidArgumentMessage(t, tc.name+": signal-with-start", err, tc.want)

		// ExecuteMultiOperation's start: it is the start operation's error, and
		// the update is aborted.
		multi := uwsRequest(t, "sa-multi-"+safeName, uuid.NewString(), "sa-multi-update-"+safeName, 1, enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING)
		multi.Operations[0].GetStartWorkflow().SearchAttributes = bad()
		_, err = ws.ExecuteMultiOperation(ctx, multi)
		if err == nil {
			t.Fatalf("%s: multi-operation with a bad start search attribute succeeded", tc.name)
		}
		opErrs := opErrors(t, err)
		requireInvalidArgumentMessage(t, tc.name+": multi-operation start", opErrs[0], tc.want)
		if !isOpAborted(opErrs[1]) {
			t.Fatalf("%s: multi-operation update error = %v, want aborted", tc.name, opErrs[1])
		}

		// CreateSchedule's own search attributes, then its start action's.
		create := createSAscheduleRequest(t, "sa-schedule-own-"+safeName)
		create.SearchAttributes = bad()
		_, err = ws.CreateSchedule(ctx, create)
		wantCreateOwn := tc.want
		if tc.wantCreateOwn != "" {
			wantCreateOwn = tc.wantCreateOwn
		}
		requireInvalidArgumentMessage(t, tc.name+": CreateSchedule's own search attributes", err, wantCreateOwn)

		create = createSAscheduleRequest(t, "sa-schedule-action-"+safeName)
		create.GetSchedule().GetAction().GetStartWorkflow().SearchAttributes = bad()
		_, err = ws.CreateSchedule(ctx, create)
		requireInvalidArgumentMessage(t, tc.name+": CreateSchedule's start action", err, tc.want)

		update := &workflowservice.UpdateScheduleRequest{
			Namespace: temporalcompat.Namespace, ScheduleId: "sa-schedule-update", Schedule: validSASchedule(t),
			RequestId: uuid.NewString(), SearchAttributes: bad(),
		}
		_, err = ws.UpdateSchedule(ctx, update)
		requireInvalidArgumentMessage(t, tc.name+": UpdateSchedule's own search attributes", err, tc.want)

		update = &workflowservice.UpdateScheduleRequest{
			Namespace: temporalcompat.Namespace, ScheduleId: "sa-schedule-update", Schedule: validSASchedule(t),
			RequestId: uuid.NewString(),
		}
		update.GetSchedule().GetAction().GetStartWorkflow().SearchAttributes = bad()
		_, err = ws.UpdateSchedule(ctx, update)
		requireInvalidArgumentMessage(t, tc.name+": UpdateSchedule's start action", err, tc.want)
	}
}

func TestSearchAttributeSizeValidationStillApplies(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(20 * time.Second)
	defer cancel()

	large := strings.Repeat("x", 2049)
	req := startRequest("sa-value-too-large")
	req.SearchAttributes = oneSearchAttribute("CustomKeywordField", typedSAPayload(t, large, enumspb.INDEXED_VALUE_TYPE_KEYWORD))
	_, err := ws.StartWorkflowExecution(ctx, req)
	requireInvalidArgumentMessage(t, "one oversized value", err,
		fmt.Sprintf("search attribute CustomKeywordField value size %d exceeds size limit %d", len(req.GetSearchAttributes().GetIndexedFields()["CustomKeywordField"].GetData()), 2048))

	// Thirty modest values pass the per-value limit but exceed the request's
	// aggregate proto size.
	totalTypes := map[string]enumspb.IndexedValueType{}
	totalFields := map[string]*commonpb.Payload{}
	for i := range 30 {
		name := fmt.Sprintf("BulkTotal%02d", i)
		totalTypes[name] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
		totalFields[name] = typedSAPayload(t, strings.Repeat("x", 1400), enumspb.INDEXED_VALUE_TYPE_KEYWORD)
	}
	addSA(t, e, totalTypes)
	attrs := searchAttributesOf(totalFields)
	if n := proto.Size(attrs); n <= 40960 {
		t.Fatalf("test search attribute proto size = %d, want over 40960", n)
	}
	req = startRequest("sa-total-too-large")
	req.SearchAttributes = attrs
	_, err = ws.StartWorkflowExecution(ctx, req)
	requireInvalidArgumentMessage(t, "oversized total", err,
		fmt.Sprintf("total size of search attributes %d exceeds size limit %d", proto.Size(attrs), 40960))
}

// TestSearchAttributeUnaliasingLooksUpTheNamespaceFirst: the server's
// UnaliasFields looks up the namespace's mapper first, so another namespace
// is NamespaceNotFound before any search attribute is checked.
func TestSearchAttributeUnaliasingLooksUpTheNamespaceFirst(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	_, err := e.client.WorkflowService().StartWorkflowExecution(ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: "another-namespace", WorkflowId: "sa-namespace-first", RequestId: uuid.NewString(),
		WorkflowType: &commonpb.WorkflowType{Name: "never-runs"}, TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
		SearchAttributes: oneSearchAttribute("MissingField", typedSAPayload(t, "x", enumspb.INDEXED_VALUE_TYPE_KEYWORD)),
	})
	var notFound *serviceerror.NamespaceNotFound
	if !errors.As(asServiceError(err), &notFound) {
		t.Fatalf("start in another namespace with an unknown search attribute: %v, want NamespaceNotFound", err)
	}
}
