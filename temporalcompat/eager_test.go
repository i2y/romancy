package temporalcompat_test

import (
	"fmt"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/i2y/romancy/temporalcompat"
)

// TestEagerWorkflowStart: with Options.EnableEagerWorkflowStart, the SDK's
// eager start gets the run's first workflow task in the start's response,
// as from a Temporal server: started by the starter, with the start's
// request ID and a history size of 0. Off, as by default on a Temporal
// server, the task goes to the worker through the task queue.
func TestEagerWorkflowStart(t *testing.T) {
	t.Parallel()
	const wfName = "eager-workflow"
	wf := func(workflow.Context) (string, error) { return "done", nil }
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%v", on), func(t *testing.T) {
			t.Parallel()
			e := newEnvWith(t, func(o *temporalcompat.Options) { o.EnableEagerWorkflowStart = on },
				worker.Options{Identity: "eager-worker"}, func(reg worker.Registry) { registerWorkflow(reg, wfName, wf) })
			ctx, cancel := rpcCtx(5 * time.Second)
			defer cancel()
			ns, err := e.client.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: temporalcompat.Namespace})
			if err != nil {
				t.Fatal(err)
			}
			if got := ns.GetNamespaceInfo().GetCapabilities().GetEagerWorkflowStart(); got != on {
				t.Fatalf("the namespace's eager workflow start capability is %v, want %v", got, on)
			}

			id := fmt.Sprintf("eager-%v", on)
			run := startWorkflow(t, e, client.StartWorkflowOptions{ID: id, EnableEagerStart: true}, wfName)
			var result string
			if err := getWorkflowResult(t, run, &result); err != nil || result != "done" {
				t.Fatalf("result %q, %v; want done", result, err)
			}
			events := collectHistory(t, e.client, id, run.GetRunID())
			started := events[2].GetWorkflowTaskStartedEventAttributes()
			if started == nil {
				t.Fatalf("event 3 is %v, want WorkflowTaskStarted", events[2].GetEventType())
			}
			desc, err := e.client.WorkflowService().DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
				Namespace: temporalcompat.Namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: id, RunId: run.GetRunID()},
			})
			if err != nil {
				t.Fatal(err)
			}
			info := desc.GetWorkflowExtendedInfo().GetRequestIdInfos()[started.GetRequestId()]
			eager := info.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED
			switch {
			case on && (!eager || started.GetIdentity() == "eager-worker" || started.GetHistorySizeBytes() != 0):
				t.Fatalf("the first task started with request ID %q, identity %q and history size %d; want the start's request ID, its identity and 0",
					started.GetRequestId(), started.GetIdentity(), started.GetHistorySizeBytes())
			case !on && (eager || started.GetIdentity() != "eager-worker" || started.GetHistorySizeBytes() == 0):
				t.Fatalf("the first task started with request ID %q, identity %q and history size %d; want a poll's request ID, the worker's identity and the size of events 1 and 2",
					started.GetRequestId(), started.GetIdentity(), started.GetHistorySizeBytes())
			}
		})
	}
}
