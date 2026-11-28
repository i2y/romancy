package temporalcompat_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	filterpb "go.temporal.io/api/filter/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

var (
	keywordKey = temporal.NewSearchAttributeKeyKeyword("CustomKeywordField")
	intKey     = temporal.NewSearchAttributeKeyInt64("CustomIntField")
)

// TestVisibilityQueries lists and counts runs by status, type, search
// attributes (set at start and upserted), and time, and pages through
// them.
func TestVisibilityQueries(t *testing.T) {
	t.Parallel()
	const done, wait = "vis-done", "vis-wait"
	doneWF := func(ctx workflow.Context, n int) error {
		return workflow.UpsertTypedSearchAttributes(ctx, intKey.ValueSet(int64(n)))
	}
	waitWF := func(ctx workflow.Context) error {
		workflow.GetSignalChannel(ctx, "done").Receive(ctx, nil)
		return nil
	}
	e := newEnv(t, func(reg worker.Registry) {
		registerWorkflow(reg, done, doneWF)
		registerWorkflow(reg, wait, waitWF)
	})
	for i := range 5 {
		run := startWorkflow(t, e, client.StartWorkflowOptions{
			ID:                    fmt.Sprintf("vis-done-%d", i),
			TypedSearchAttributes: temporal.NewSearchAttributes(keywordKey.ValueSet(fmt.Sprintf("k%d", i%2))),
			Memo:                  map[string]any{"i": i},
		}, done, i)
		if err := getWorkflowResult(t, run, nil); err != nil {
			t.Fatal(err)
		}
	}
	startWorkflow(t, e, client.StartWorkflowOptions{ID: "vis-wait-0"}, wait)
	startWorkflow(t, e, client.StartWorkflowOptions{ID: "vis-wait-1"}, wait)

	list := func(query string, size int32, token []byte) *workflowservice.ListWorkflowExecutionsResponse {
		t.Helper()
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		res, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: query, PageSize: size, NextPageToken: token})
		if err != nil {
			t.Fatalf("list %q: %v", query, err)
		}
		return res
	}
	ids := func(query string) []string {
		t.Helper()
		res := list(query, 0, nil).GetExecutions()
		out := make([]string, 0, len(res))
		for _, ex := range res {
			out = append(out, ex.GetExecution().GetWorkflowId())
		}
		return out
	}
	count := func(query string) int64 {
		t.Helper()
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		res, err := e.client.CountWorkflow(ctx, &workflowservice.CountWorkflowExecutionsRequest{Query: query})
		if err != nil {
			t.Fatalf("count %q: %v", query, err)
		}
		return res.GetCount()
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"ExecutionStatus = 'Running'", []string{"vis-wait-1", "vis-wait-0"}},
		{"WorkflowType = 'vis-done' AND CustomKeywordField = 'k1'", []string{"vis-done-3", "vis-done-1"}},
		{"CustomIntField >= 3 ORDER BY CustomIntField", []string{"vis-done-3", "vis-done-4"}},
		{"CustomIntField BETWEEN 1 AND 2 OR WorkflowId = 'vis-wait-0' ORDER BY WorkflowId DESC", []string{"vis-wait-0", "vis-done-2", "vis-done-1"}},
		{"WorkflowId STARTS_WITH 'vis-wait' ORDER BY StartTime ASC", []string{"vis-wait-0", "vis-wait-1"}},
		{"CloseTime IS NULL", []string{"vis-wait-1", "vis-wait-0"}},
		{"ExecutionStatus = 'Completed' AND CustomKeywordField != 'k0' ORDER BY StartTime", []string{"vis-done-1", "vis-done-3"}},
	} {
		if got := ids(tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("list %q = %v, want %v", tc.query, got, tc.want)
		}
	}
	// The default order: open runs first, then the latest closed.
	if got := ids(""); !slices.Equal(got, []string{"vis-wait-1", "vis-wait-0", "vis-done-4", "vis-done-3", "vis-done-2", "vis-done-1", "vis-done-0"}) {
		t.Errorf("default order = %v", got)
	}
	if n := count("ExecutionStatus = 'Completed'"); n != 5 {
		t.Errorf("count completed = %d", n)
	}

	// Search attributes and memo in the results.
	ex := list("WorkflowId = 'vis-done-3'", 0, nil).GetExecutions()[0]
	if ex.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED || ex.GetCloseTime() == nil || ex.GetExecutionDuration() == nil {
		t.Errorf("listed run: %v", ex)
	}
	if _, ok := ex.GetSearchAttributes().GetIndexedFields()["CustomIntField"]; !ok {
		t.Errorf("listed run has no CustomIntField: %v", ex.GetSearchAttributes())
	}
	if _, ok := ex.GetMemo().GetFields()["i"]; !ok {
		t.Errorf("listed run has no memo: %v", ex.GetMemo())
	}
	if ex.GetRootExecution().GetWorkflowId() != "vis-done-3" {
		t.Errorf("root execution = %v", ex.GetRootExecution())
	}

	// Pages of two: every run once, in order, even when a run starts
	// between two pages.
	var paged []string
	var token []byte
	for pages := 0; ; pages++ {
		res := list("WorkflowType = 'vis-done'", 2, token)
		for _, ex := range res.GetExecutions() {
			paged = append(paged, ex.GetExecution().GetWorkflowId())
		}
		if pages == 0 {
			run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "vis-done-late"}, done, 9)
			if err := getWorkflowResult(t, run, nil); err != nil {
				t.Fatal(err)
			}
		}
		if token = res.GetNextPageToken(); token == nil {
			break
		}
	}
	if !slices.Equal(paged, []string{"vis-done-4", "vis-done-3", "vis-done-2", "vis-done-1", "vis-done-0"}) {
		t.Errorf("pages = %v", paged)
	}

	// GROUP BY ExecutionStatus.
	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	grouped, err := e.client.CountWorkflow(ctx, &workflowservice.CountWorkflowExecutionsRequest{Query: "GROUP BY ExecutionStatus"})
	if err != nil {
		t.Fatal(err)
	}
	if grouped.GetCount() != 8 || len(grouped.GetGroups()) != 2 || grouped.GetGroups()[0].GetCount() != 6 ||
		string(grouped.GetGroups()[0].GetGroupValues()[0].GetData()) != `"Completed"` {
		t.Errorf("grouped count = %v", grouped)
	}

	// Bad queries are InvalidArgument.
	for _, q := range []string{"Foo = 'x'", "WorkflowType = ", "ExecutionStatus = 'Sleeping'", "CustomIntField = 'x'"} {
		_, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: q})
		var invalid *serviceerror.InvalidArgument
		if !errors.As(err, &invalid) {
			t.Errorf("list %q: %v, want InvalidArgument", q, err)
		}
	}

	// The deprecated calls.
	open, err := e.client.ListOpenWorkflow(ctx, &workflowservice.ListOpenWorkflowExecutionsRequest{
		StartTimeFilter: &filterpb.StartTimeFilter{EarliestTime: nil},
		Filters:         &workflowservice.ListOpenWorkflowExecutionsRequest_TypeFilter{TypeFilter: &filterpb.WorkflowTypeFilter{Name: wait}},
	})
	if err != nil || len(open.GetExecutions()) != 2 {
		t.Errorf("list open: %v, %v", open, err)
	}
	closed, err := e.client.ListClosedWorkflow(ctx, &workflowservice.ListClosedWorkflowExecutionsRequest{
		Filters: &workflowservice.ListClosedWorkflowExecutionsRequest_ExecutionFilter{ExecutionFilter: &filterpb.WorkflowExecutionFilter{WorkflowId: "vis-done-2"}},
	})
	if err != nil || len(closed.GetExecutions()) != 1 || closed.GetExecutions()[0].GetExecution().GetWorkflowId() != "vis-done-2" {
		t.Errorf("list closed: %v, %v", closed, err)
	}

	sa, err := e.client.GetSearchAttributes(ctx)
	if err != nil || sa.GetKeys()["CustomKeywordField"] != enumspb.INDEXED_VALUE_TYPE_KEYWORD || sa.GetKeys()["WorkflowId"] != enumspb.INDEXED_VALUE_TYPE_KEYWORD {
		t.Errorf("search attributes: %v, %v", sa, err)
	}
	for _, id := range []string{"vis-wait-0", "vis-wait-1"} {
		if err := e.client.SignalWorkflow(ctx, id, "", "done", nil); err != nil {
			t.Fatal(err)
		}
	}
}
