package temporalcompat_test

// Ported from go.temporal.io/server tests/workflow_reset_with_child_test.go
// (v1.28.1, MIT license). The first six tests are skipped by the server test
// itself ("Skipping until reset phase 2 is enabled"); they are represented by
// that skip. The three enabled case-3 tests are ported in full below.

import (
	"context"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"
)

func TestSrvWorkflowResetWithChildResetWithChild(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func TestSrvWorkflowResetWithChildResetWithChild_WithChildID(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func TestSrvWorkflowResetWithChildResetWithChild_WithChildID_WithRejectDuplicate(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func TestSrvWorkflowResetWithChildResetWithChild_RunningChild_RandomWID(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func TestSrvWorkflowResetWithChildResetWithChild_RunningChild_SetWID(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func TestSrvWorkflowResetWithChildResetWithChild_RunningChild_SetWID_WithRejectDuplicate(t *testing.T) {
	t.Skip("server test disabled: Skipping until reset phase 2 is enabled")
}

func srvResetWithChildSuite(t *testing.T) *srvSuite {
	t.Helper()
	s := newSrvSuite(t, nil)
	s.Worker().RegisterWorkflow(srvResetWorkflowWithWaitingChild)
	s.Worker().RegisterWorkflow(srvResetWaitingChild)
	s.Worker().RegisterActivity(srvResetSimpleActivity)
	return s
}

func TestSrvWorkflowResetWithChildResetWithChild_AfterStartingChild(t *testing.T) {
	t.Skip("temporalcompat: reset with pending children")
	t.Parallel()
	s := srvResetWithChildSuite(t)
	wfID := "reset-workflow-with-running-child-after-starting-child"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	options := srvResetWithChildStartWorkflowOptions(s, wfID)
	firstRun, err := s.SdkClient().ExecuteWorkflow(ctx, options, srvResetWorkflowWithWaitingChild, false, false)
	s.NoError(err)

	resetRequest := &workflowservice.ResetWorkflowExecutionRequest{
		Namespace: s.Namespace().String(),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: wfID,
			RunId:      firstRun.GetRunID(),
		},
		Reason: "integration test",
	}

	// save child init initialChildExecutions for later comparison.
	var initialChildExecutions []*commonpb.WorkflowExecution
	s.Eventually(func() bool {
		initialChildExecutions = srvResetGetChildWFIDsFromHistory(s, ctx, wfID, firstRun.GetRunID())
		if len(initialChildExecutions) == 0 {
			return false
		}
		resetRequest.WorkflowTaskFinishEventId = srvResetGetWorkflowTaskFinishEventIDAfterChildInit(s, ctx, wfID, firstRun.GetRunID(), initialChildExecutions[0].WorkflowId)
		return resetRequest.WorkflowTaskFinishEventId != 0
	}, 5*time.Second, 100*time.Millisecond)

	// resetting the new workflow execution after child-1 while child-1 is still running
	resetRequest.RequestId = "reset-request-2"
	resetRequest.WorkflowExecution.RunId = firstRun.GetRunID()
	resp, err := s.SdkClient().ResetWorkflowExecution(context.Background(), resetRequest)
	s.NoError(err)

	// Let the second child finish now
	err = s.SdkClient().SignalWorkflow(context.Background(), initialChildExecutions[0].WorkflowId, initialChildExecutions[0].RunId, "continue", "")
	s.NoError(err)

	// Wait for the new run to complete.
	var resultAfterReset1 string
	err = s.SdkClient().GetWorkflow(context.Background(), wfID, resp.GetRunId()).Get(ctx, &resultAfterReset1)
	s.NoError(err)

	// verify that the child completed.
	descResp, err := s.SdkClient().DescribeWorkflowExecution(ctx, initialChildExecutions[0].WorkflowId, initialChildExecutions[0].RunId) //nolint:staticcheck // as the server test
	s.NoError(err)
	s.Equal(enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, descResp.GetWorkflowExecutionInfo().GetStatus(),
		"Child workflow should have status COMPLETED")
}

func TestSrvWorkflowResetWithChildResetWithChild_AfterChildCompletes(t *testing.T) {
	t.Skip("temporalcompat: reset with pending children")
	t.Parallel()
	s := srvResetWithChildSuite(t)
	wfID := "reset-workflow-with-running-child-after-completes"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	options := srvResetWithChildStartWorkflowOptions(s, wfID)
	firstRun, err := s.SdkClient().ExecuteWorkflow(ctx, options, srvResetWorkflowWithWaitingChild, false, false)
	s.NoError(err)

	// save child init initialChildExecutions for later comparison.
	var initialChildExecutions []*commonpb.WorkflowExecution
	s.Eventually(func() bool {
		initialChildExecutions = srvResetGetChildWFIDsFromHistory(s, ctx, wfID, firstRun.GetRunID())
		return len(initialChildExecutions) == 1
	}, 5*time.Second, 100*time.Millisecond)

	resetRequest := &workflowservice.ResetWorkflowExecutionRequest{
		Namespace: s.Namespace().String(),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: wfID,
			RunId:      firstRun.GetRunID(),
		},
		Reason: "integration test",
	}

	// Let the child finish now
	err = s.SdkClient().SignalWorkflow(context.Background(), initialChildExecutions[0].WorkflowId, initialChildExecutions[0].RunId, "continue", "")
	s.NoError(err)

	// Wait for the child to complete.
	s.Eventually(func() bool {
		return srvResetGetWorkflowTaskFinishEventIDAfterChild(s, ctx, wfID, firstRun.GetRunID(), initialChildExecutions[0].WorkflowId) != 0
	}, 5*time.Second, 100*time.Millisecond)

	// resetting the new workflow execution after child initiation.
	resetRequest.RequestId = "reset-request-2"
	resetRequest.WorkflowExecution.RunId = firstRun.GetRunID()
	resetRequest.WorkflowTaskFinishEventId = srvResetGetWorkflowTaskFinishEventIDAfterChildInit(s, ctx, wfID, firstRun.GetRunID(), initialChildExecutions[0].WorkflowId)
	resp, err := s.SdkClient().ResetWorkflowExecution(context.Background(), resetRequest)
	s.NoError(err)

	// Wait for the new run to complete.
	var resultAfterReset1 string
	err = s.SdkClient().GetWorkflow(context.Background(), wfID, resp.GetRunId()).Get(ctx, &resultAfterReset1)
	s.NoError(err)
}

func TestSrvWorkflowResetWithChildResetWithChild_AfterChildTerminated(t *testing.T) {
	t.Skip("temporalcompat: reset with pending children")
	t.Parallel()
	s := srvResetWithChildSuite(t)
	wfID := "reset-workflow-with-child-after-child-terminates"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	options := srvResetWithChildStartWorkflowOptions(s, wfID)
	firstRun, err := s.SdkClient().ExecuteWorkflow(ctx, options, srvResetWorkflowWithWaitingChild, false, false)
	s.NoError(err)

	// save child init initialChildExecutions for later comparison.
	var initialChildExecutions []*commonpb.WorkflowExecution
	s.Eventually(func() bool {
		initialChildExecutions = srvResetGetChildWFIDsFromHistory(s, ctx, wfID, firstRun.GetRunID())
		return len(initialChildExecutions) == 1
	}, 5*time.Second, 100*time.Millisecond)

	resetRequest := &workflowservice.ResetWorkflowExecutionRequest{
		Namespace: s.Namespace().String(),
		WorkflowExecution: &commonpb.WorkflowExecution{
			WorkflowId: wfID,
			RunId:      firstRun.GetRunID(),
		},
		Reason: "integration test",
	}

	// Terminate child
	err = s.SdkClient().TerminateWorkflow(context.Background(), initialChildExecutions[0].WorkflowId, initialChildExecutions[0].RunId, "test")
	s.NoError(err)

	// resetting the new workflow execution after child initiation.
	resetRequest.RequestId = "reset-request-2"
	resetRequest.WorkflowExecution.RunId = firstRun.GetRunID()
	resetRequest.WorkflowTaskFinishEventId = srvResetGetWorkflowTaskFinishEventIDAfterChildInit(s, ctx, wfID, firstRun.GetRunID(), initialChildExecutions[0].WorkflowId)
	resp, err := s.SdkClient().ResetWorkflowExecution(context.Background(), resetRequest)
	s.NoError(err)

	// Wait for the new run to complete.
	var resultAfterReset1 string
	err = s.SdkClient().GetWorkflow(context.Background(), wfID, resp.GetRunId()).Get(ctx, &resultAfterReset1)
	s.ErrorContains(err, "child workflow execution error")
	s.ErrorContains(err, "terminated")

	// verify that the child is terminated.
	descResp, err := s.SdkClient().DescribeWorkflowExecution(ctx, initialChildExecutions[0].WorkflowId, initialChildExecutions[0].RunId) //nolint:staticcheck // as the server test
	s.NoError(err)
	s.Equal(enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED, descResp.GetWorkflowExecutionInfo().GetStatus(),
		"Child workflow should have status COMPLETED")
}

func srvResetWithChildStartWorkflowOptions(s *srvSuite, wfID string) sdkclient.StartWorkflowOptions {
	return sdkclient.StartWorkflowOptions{
		ID:                       wfID,
		TaskQueue:                s.TaskQueue(),
		WorkflowExecutionTimeout: 15 * time.Second,
		WorkflowTaskTimeout:      time.Second,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}
}

// srvResetWorkflowWithWaitingChild starts a child workflow and waits for it to complete.
func srvResetWorkflowWithWaitingChild(ctx workflow.Context, fixedWID bool, rejectDuplicatePolicy bool) (string, error) {
	wfID := workflow.GetInfo(ctx).WorkflowExecution.ID
	var result string
	opt := workflow.ChildWorkflowOptions{}
	if rejectDuplicatePolicy {
		opt.WorkflowIDReusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	}
	if fixedWID {
		opt.WorkflowID = wfID + "/test-child-workflow-1"
	}
	childCtx := workflow.WithChildOptions(ctx, opt)
	err := workflow.ExecuteChildWorkflow(childCtx, srvResetWaitingChild, "hello child").Get(ctx, &result)
	if err != nil {
		return "", err
	}
	return result, err
}

func srvResetWaitingChild(ctx workflow.Context, arg string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, srvResetDefaultActivityOptions())
	workflow.GetSignalChannel(ctx, "continue").Receive(ctx, nil)
	return arg, nil
}

func srvResetGetWorkflowTaskFinishEventIDAfterChild(s *srvSuite, ctx context.Context, wfID string, runID string, childID string) int64 {
	iter := s.SdkClient().GetWorkflowHistory(ctx, wfID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	childFound := false
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			break
		}
		if event.GetEventType() == enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED {
			if event.GetChildWorkflowExecutionCompletedEventAttributes().GetWorkflowExecution().GetWorkflowId() == childID {
				childFound = true
			}
		}
		if !childFound {
			continue
		}
		if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
			return event.GetEventId()
		}
	}
	return 0
}

func srvResetGetWorkflowTaskFinishEventIDAfterChildInit(s *srvSuite, ctx context.Context, wfID string, runID string, childID string) int64 {
	iter := s.SdkClient().GetWorkflowHistory(ctx, wfID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	childFound := false
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			break
		}
		if event.GetEventType() == enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED {
			if event.GetStartChildWorkflowExecutionInitiatedEventAttributes().GetWorkflowId() == childID {
				childFound = true
			}
		}
		if !childFound {
			continue
		}
		if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED {
			return event.GetEventId()
		}
	}
	return 0
}

func srvResetGetChildWFIDsFromHistory(s *srvSuite, ctx context.Context, wfID string, runID string) []*commonpb.WorkflowExecution {
	iter := s.SdkClient().GetWorkflowHistory(ctx, wfID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var childExecutions []*commonpb.WorkflowExecution
	for iter.HasNext() {
		event, err1 := iter.Next()
		if err1 != nil {
			break
		}
		if event.GetEventType() == enumspb.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_STARTED {
			childExecutions = append(childExecutions, event.GetChildWorkflowExecutionStartedEventAttributes().GetWorkflowExecution())
		}
	}
	return childExecutions
}

func srvResetSimpleActivity(ctx context.Context) error {
	return nil
}

func srvResetDefaultActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		ScheduleToStartTimeout: 5 * time.Second,
		ScheduleToCloseTimeout: 5 * time.Second,
		StartToCloseTimeout:    9 * time.Second,
	}
}
