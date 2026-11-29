package temporalcompat_test

import (
	"context"
	"slices"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// TestReplayKeepsTheTasksBuildIDs: as on a Temporal server, which reports
// build ID based versioning, the SDK sends its build ID as a version stamp
// instead of a binary checksum, and the task events record it: the
// started events the poll's, the completed events the completion's, an
// activity's started event the response's. A worker that replays the
// history then sees in GetCurrentBuildID the build ID of the worker that
// completed each task.
func TestReplayKeepsTheTasksBuildIDs(t *testing.T) {
	t.Parallel()
	const (
		wfName  = "build-id-workflow"
		actName = "build-id-activity"
		buildID = "build-a"
	)
	wf := func(ctx workflow.Context) error {
		var seen []string
		if err := workflow.SetQueryHandler(ctx, "seen", func() ([]string, error) { return seen, nil }); err != nil {
			return err
		}
		seen = append(seen, workflow.GetInfo(ctx).GetCurrentBuildID())
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, nil); err != nil {
			return err
		}
		seen = append(seen, workflow.GetInfo(ctx).GetCurrentBuildID())
		return nil
	}
	e := newEnvWith(t, nil, worker.Options{BuildID: buildID}, func(reg worker.Registry) { //nolint:staticcheck // the build ID the server records
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, func(context.Context) error { return nil })
	})
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	info, err := e.client.WorkflowService().GetSystemInfo(ctx, &workflowservice.GetSystemInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if c := info.GetCapabilities(); !c.GetBuildIdBasedVersioning() || !c.GetSupportsSchedules() || !c.GetUpsertMemo() || !c.GetCountGroupByExecutionStatus() {
		t.Fatalf("capabilities %v, want those of a Temporal server", c)
	}

	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "build-id"}, wfName)
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	for _, ev := range collectHistory(t, e.client, "build-id", run.GetRunID()) {
		var got string
		switch ev.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED:
			got = ev.GetWorkflowTaskStartedEventAttributes().GetWorkerVersion().GetBuildId() //nolint:staticcheck // as the server
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
			a := ev.GetWorkflowTaskCompletedEventAttributes()
			if a.GetBinaryChecksum() != "" { //nolint:staticcheck // as the server
				t.Errorf("event %d has the binary checksum %q, which the SDK leaves out for a server with build ID based versioning", ev.GetEventId(), a.GetBinaryChecksum()) //nolint:staticcheck // as the server
			}
			got = a.GetWorkerVersion().GetBuildId() //nolint:staticcheck // as the server
		case enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
			got = ev.GetActivityTaskStartedEventAttributes().GetWorkerVersion().GetBuildId() //nolint:staticcheck // as the server
		default:
			continue
		}
		if got != buildID {
			t.Errorf("event %d %v has the build ID %q, want %q", ev.GetEventId(), ev.GetEventType(), got, buildID)
		}
	}

	// A query of a closed run replays all of its history.
	v, err := e.client.QueryWorkflow(ctx, "build-id", run.GetRunID(), "seen")
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	if err := v.Get(&seen); err != nil {
		t.Fatal(err)
	}
	if want := []string{buildID, buildID}; !slices.Equal(seen, want) {
		t.Fatalf("the replayed tasks saw the build IDs %q, want %q", seen, want)
	}
}
