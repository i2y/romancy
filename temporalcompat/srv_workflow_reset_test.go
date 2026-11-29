package temporalcompat_test

// Ported from the functional tests of Temporal server v1.28.1 (MIT
// license; see NOTICE.md).

// Ported from go.temporal.io/server tests/workflow_reset_test.go (v1.28.1,
// MIT license). The server tests read the reset run link, the status and
// the original execution run ID of the runs from the admin service's
// DescribeMutableState. Here they read them through the public API: the
// reset run link is DescribeWorkflowExecution's
// WorkflowExtendedInfo.ResetRunId, the status its
// WorkflowExecutionInfo.Status, and the original execution run ID is in the
// run's WorkflowExecutionStarted event. Each run of prepareSingleRun polls a
// fixed task queue (the server test randomizes it per run).
// TestResetWorkflowWithOptionsUpdate and TestBatchResetWithOptionsUpdate
// use reset post-operations.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/types/known/durationpb"
)

const srvResetTaskQueue = "srv-reset-tq"

func newSrvResetSuite(t *testing.T) *srvSuite {
	t.Helper()
	t.Parallel()
	return newSrvSuite(t, nil, srvResetTaskQueue)
}

// No explicit base run provided. current run is still running.
func TestSrvWorkflowResetNoBaseCurrentRunning(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 1, true)
	currentRunID := runs[0]

	// Reset the current run (i.e don't give an explicit runID)
	resp, err := s.FrontendClient().ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace:                 s.Namespace().String(),
		WorkflowExecution:         &commonpb.WorkflowExecution{WorkflowId: workflowID},
		Reason:                    "testing-reset",
		RequestId:                 uuid.NewString(),
		WorkflowTaskFinishEventId: srvResetFirstWFTaskCompleteEventID(s, ctx, workflowID, currentRunID),
	})
	s.NoError(err)
	newRunID := resp.RunId

	// Current run is the assumed base run. The new run should be linked to this one.
	srvResetAssertLink(s, ctx, workflowID, currentRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
}

// No explicit base run provided. current run is closed.
func TestSrvWorkflowResetNoBaseCurrentClosed(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 1, false)
	currentRunID := runs[0]

	// Reset the current run (i.e don't give an explicit runID)
	resp, err := s.FrontendClient().ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace:                 s.Namespace().String(),
		WorkflowExecution:         &commonpb.WorkflowExecution{WorkflowId: workflowID},
		Reason:                    "testing-reset",
		RequestId:                 uuid.NewString(),
		WorkflowTaskFinishEventId: srvResetFirstWFTaskCompleteEventID(s, ctx, workflowID, currentRunID),
	})
	s.NoError(err)
	newRunID := resp.RunId

	// Current run is the assumed base run. The new run should be linked to this one.
	srvResetAssertLink(s, ctx, workflowID, currentRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
}

// Explicit base run is provided to be reset and its the same as currently running execution.
func TestSrvWorkflowResetSameBaseCurrentRunning(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 1, true)
	baseRunID := runs[0]
	currentRunID := runs[0]

	newRunID := srvResetPerform(s, ctx, workflowID, baseRunID)

	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
}

// Explicit base run is provided. Its the same as current and is in closed state.
func TestSrvWorkflowResetSameBaseCurrentClosed(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 1, false)
	baseRunID := runs[0]
	currentRunID := runs[0]

	newRunID := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
}

// Explicit base run is provided. It is different from the currently running execution.
func TestSrvWorkflowResetDifferentBaseCurrentRunning(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 2, true)
	baseRunID := runs[0]
	currentRunID := runs[1]

	newRunID := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
}

// Explicit base run is provided. It is different from the current run which in closed state.
func TestSrvWorkflowResetDifferentBaseCurrentClosed(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 2, false)
	baseRunID := runs[0]
	currentRunID := runs[1]

	newRunID := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
}

// Base is reset multuple times. Assert that each time it point to the new run.
func TestSrvWorkflowResetRepeatedResets(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 2, false)
	baseRunID := runs[0]
	currentRunID := runs[1]

	newRunID1 := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID1)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)

	// reset again and ensure the pointer in base is also updated.
	newRunID2 := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID2)                                      // base -> newRunID2
	srvResetAssertStatus(s, ctx, workflowID, newRunID1, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED) // newRunID1 was the current run.
}

// Explicit base run is provided. There are more closed runs between base and the current run. Asserts that no other runs apart from base & current are mutated.
func TestSrvWorkflowResetWithMoreClosedRuns(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 5, false)
	baseRunID := runs[0]
	currentRunID := runs[4]
	noChangeRuns := runs[1:4]

	newRunID := srvResetPerform(s, ctx, workflowID, baseRunID)
	srvResetAssertLink(s, ctx, workflowID, baseRunID, newRunID)
	srvResetAssertStatus(s, ctx, workflowID, currentRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)

	// assert that these runs don't have any links and their status remains completed.
	for _, noChangeRunID := range noChangeRuns {
		srvResetAssertLink(s, ctx, workflowID, noChangeRunID, "") // empty link
		srvResetAssertStatus(s, ctx, workflowID, noChangeRunID, enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
	}
}

func TestSrvWorkflowResetOriginalExecutionRunId(t *testing.T) {
	s := newSrvResetSuite(t)
	workflowID := "test-reset" + uuid.NewString()
	ctx := testcore.NewContext()
	runs := srvResetSetupRuns(s, ctx, workflowID, 1, true)
	baseRunID := runs[0]
	// Reset the current run repeatedly. Verify that each time the new run points to the original baseRunID
	for i := 0; i < 5; i++ {
		currentRunID := srvResetPerform(s, ctx, workflowID, baseRunID)
		events := s.GetHistory(s.Namespace().String(), &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: currentRunID})
		s.Equal(baseRunID, events[0].GetWorkflowExecutionStartedEventAttributes().GetOriginalExecutionRunId())
	}
}

func TestSrvWorkflowResetResetWorkflowWithOptionsUpdate(t *testing.T) {
	t.Skip("not supported: reset post-operations (PostResetOperations)")
}

func TestSrvWorkflowResetBatchResetWithOptionsUpdate(t *testing.T) {
	t.Skip("not supported: reset post-operations (PostResetOperations)")
}

// Helper methods

// srvResetFirstWFTaskCompleteEventID finds the first event corresponding to workflow task completion. This can be used as a good reset point for tests in this suite.
func srvResetFirstWFTaskCompleteEventID(s *srvSuite, ctx context.Context, workflowID string, runID string) int64 {
	hist := s.SdkClient().GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for hist.HasNext() {
		event, err := hist.Next()
		s.NoError(err)
		if event.EventType == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
			return event.EventId
		}
	}
	s.FailNow("Couldn't find a workflow task complete event for workflowID:[%s], runID:[%s]", workflowID, runID)
	return 0
}

// srvResetPerform is a helper method to reset the given workflow run and assert that it is successful.
func srvResetPerform(s *srvSuite, ctx context.Context, workflowID string, runID string) string {
	// Reset the workflow by providing the explicit runID (base run) to reset.
	resp, err := s.FrontendClient().ResetWorkflowExecution(ctx, &workflowservice.ResetWorkflowExecutionRequest{
		Namespace:                 s.Namespace().String(),
		WorkflowExecution:         &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
		Reason:                    "testing-reset",
		RequestId:                 uuid.NewString(),
		WorkflowTaskFinishEventId: srvResetFirstWFTaskCompleteEventID(s, ctx, workflowID, runID),
	})
	s.NoError(err)
	return resp.RunId
}

// srvResetAssertStatus asserts that the given run has the expected status
// (the server test's assertMutableStateStatus).
func srvResetAssertStatus(s *srvSuite, ctx context.Context, workflowID string, runID string, expectedStatus enumspb.WorkflowExecutionStatus) {
	desc, err := s.FrontendClient().DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: s.Namespace().String(),
		Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
	})
	s.NoError(err)
	s.Equal(expectedStatus, desc.GetWorkflowExecutionInfo().GetStatus())
}

// srvResetAssertLink asserts that the reset runID is properly recorded in
// the given run (the server test's assertResetWorkflowLink).
func srvResetAssertLink(s *srvSuite, ctx context.Context, workflowID string, runID string, expectedLinkRunID string) {
	desc, err := s.FrontendClient().DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: s.Namespace().String(),
		Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
	})
	s.NoError(err)
	s.Equal(expectedLinkRunID, desc.GetWorkflowExtendedInfo().GetResetRunId())
}

// helper method to setup the test run in the required configuration. It creates a total of n runs. If isCurrentRunning is true then the last run is kept open.
func srvResetSetupRuns(s *srvSuite, ctx context.Context, workflowID string, n int, isCurrentRunning bool) []string {
	runs := []string{}
	for i := 0; i < n-1; i++ {
		runs = append(runs, srvResetPrepareSingleRun(s, ctx, workflowID, false))
	}
	runs = append(runs, srvResetPrepareSingleRun(s, ctx, workflowID, isCurrentRunning))
	return runs
}

func srvResetPrepareSingleRun(s *srvSuite, ctx context.Context, workflowID string, isRunning bool) string {
	identity := "worker-identity"
	taskQueueName := srvResetTaskQueue
	taskQueue := &taskqueuepb.TaskQueue{
		Name: taskQueueName,
		Kind: enumspb.TASK_QUEUE_KIND_NORMAL,
	}

	run, err := s.SdkClient().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		TaskQueue: taskQueueName,
		ID:        workflowID,
	}, "test-workflow-arg")
	s.NoError(err)

	pollWTResp, err := s.FrontendClient().PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: s.Namespace().String(),
		TaskQueue: taskQueue,
		Identity:  "test",
	})
	s.NoError(err)

	_, err = s.FrontendClient().RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		TaskToken: pollWTResp.TaskToken,
		Commands: []*commandpb.Command{{
			CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
			Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{
				ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityId: "test-activity-id",
					TaskQueue:  taskQueue,

					ActivityType:        &commonpb.ActivityType{Name: "test-activity-name"},
					Input:               payloads.EncodeBytes([]byte{}),
					StartToCloseTimeout: durationpb.New(10 * time.Second),
				},
			},
		}},
	})
	s.NoError(err)

	// keep the workflow running if requested.
	if isRunning {
		return run.GetRunID()
	}

	pollATResp, err := s.FrontendClient().PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
		Namespace: s.Namespace().String(),
		TaskQueue: taskQueue,
		Identity:  identity,
	})
	s.NoError(err)
	_, err = s.FrontendClient().RespondActivityTaskCompleted(ctx, &workflowservice.RespondActivityTaskCompletedRequest{
		TaskToken: pollATResp.TaskToken,
	})
	s.NoError(err)

	pollWTResp, err = s.FrontendClient().PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: s.Namespace().String(),
		TaskQueue: taskQueue,
		Identity:  "test",
	})
	s.NoError(err)

	_, err = s.FrontendClient().RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		TaskToken: pollWTResp.TaskToken,
		Commands: []*commandpb.Command{{
			CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
			Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
				CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{},
			},
		}},
	})
	s.NoError(err)
	return run.GetRunID()
}
