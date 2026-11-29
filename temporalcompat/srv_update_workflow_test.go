package temporalcompat_test

// Ported from go.temporal.io/server tests/update_workflow_test.go (v1.28.1).
// TestEmptySpeculativeWorkflowTask_AcceptComplete is present but skips: it
// asserts server test-cluster metrics capture, which is not part of the
// temporalcompat service surface. Only the three AcceptComplete workflow-task
// placement tests after it and the three corresponding Reject tests are
// ported in this batch. Not ported (not finished):
// TestRunningWorkflowTask_NewEmptySpeculativeWorkflowTask_Rejected,
// TestRunningWorkflowTask_NewNotEmptySpeculativeWorkflowTask_Rejected,
// TestValidateWorkerMessages,
// TestStickySpeculativeWorkflowTask_AcceptComplete,
// TestStickySpeculativeWorkflowTask_AcceptComplete_StickyWorkerUnavailable,
// Test1stAccept_2ndAccept_2ndComplete_1stComplete,
// Test1stAccept_2ndReject_1stComplete,
// TestStartedSpeculativeWorkflowTask_ConvertToNormalBecauseOfBufferedSignal,
// TestScheduledSpeculativeWorkflowTask_ConvertToNormalBecauseOfSignal,
// TestSpeculativeWorkflowTask_StartToCloseTimeout,
// TestSpeculativeWorkflowTask_ScheduleToStartTimeout,
// TestSpeculativeWorkflowTask_ScheduleToStartTimeoutOnNormalTaskQueue,
// TestStartedSpeculativeWorkflowTask_TerminateWorkflow,
// TestScheduledSpeculativeWorkflowTask_TerminateWorkflow,
// TestCompleteWorkflow_AbortUpdates, TestSpeculativeWorkflowTask_Heartbeat,
// TestScheduledSpeculativeWorkflowTask_LostUpdate,
// TestStartedSpeculativeWorkflowTask_LostUpdate,
// TestFirstNormalWorkflowTask_UpdateResurrectedAfterRegistryCleared,
// TestScheduledSpeculativeWorkflowTask_DeduplicateID,
// TestStartedSpeculativeWorkflowTask_DeduplicateID,
// TestCompletedSpeculativeWorkflowTask_DeduplicateID,
// TestStaleSpeculativeWorkflowTask_Fail_BecauseOfDifferentStartedId,
// TestStaleSpeculativeWorkflowTask_Fail_BecauseOfDifferentStartTime,
// TestStaleSpeculativeWorkflowTask_Fail_NewWorkflowTaskWith2Updates,
// TestSpeculativeWorkflowTask_WorkerSkippedProcessing_RejectByServer,
// TestSpeculativeWorkflowTask_QueryFailureClearsWFContext,
// TestContinueAsNew_UpdateIsNotCarriedOver,
// TestContinueAsNew_Suggestion, and TestUpdateWithStart.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
)

func TestSrvUpdateWorkflowEmptySpeculativeWorkflowTask_AcceptComplete(t *testing.T) {
	t.Skip("not supported: server test-cluster metrics capture")
}

func TestSrvUpdateWorkflowNotEmptySpeculativeWorkflowTask_AcceptComplete(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)

	testCases := []struct {
		name     string
		useRunID bool
	}{
		{
			name:     "with RunID",
			useRunID: true,
		},
		{
			name:     "without RunID",
			useRunID: false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			tv := testvars.New(s.T())

			runID := s.startWorkflow(tv)

			wtHandlerCalls := 0
			wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
				wtHandlerCalls++
				switch wtHandlerCalls {
				case 1:
					// Completes first WT with update unrelated command.
					return []*commandpb.Command{{
						CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
						Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
							ActivityId:             tv.ActivityID(),
							ActivityType:           tv.ActivityType(),
							TaskQueue:              tv.TaskQueue(),
							ScheduleToCloseTimeout: tv.Any().InfiniteTimeout(),
						}},
					}}, nil
				case 2:
					s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 ActivityTaskScheduled
  6 WorkflowTaskScheduled // Speculative WFT with ActivityTaskScheduled(5) event after WorkflowTaskCompleted(4).
  7 WorkflowTaskStarted
`, task.History)
					return s.UpdateAcceptCompleteCommands(tv), nil
				default:
					s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
					return nil, nil
				}
			}

			msgHandlerCalls := 0
			msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
				msgHandlerCalls++
				switch msgHandlerCalls {
				case 1:
					return nil, nil
				case 2:
					updRequestMsg := task.Messages[0]
					updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

					s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
					s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
					s.EqualValues(6, updRequestMsg.GetEventId())

					return s.UpdateAcceptCompleteMessages(tv, updRequestMsg), nil
				default:
					s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
					return nil, nil
				}
			}

			poller := &srvTaskPoller{
				Client:              s.FrontendClient(),
				Namespace:           s.Namespace().String(),
				TaskQueue:           tv.TaskQueue(),
				Identity:            tv.WorkerIdentity(),
				WorkflowTaskHandler: wtHandler,
				MessageHandler:      msgHandler,
				Logger:              s.Logger,
				T:                   s.T(),
			}

			// Drain first WT.
			_, err := poller.PollAndProcessWorkflowTask()
			s.NoError(err)

			updateResultCh := s.sendUpdateNoError(srvUseRunID(tv, tc.useRunID, runID))

			// Process update in workflow.
			res, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
			s.NoError(err)
			s.NotNil(res)
			updateResult := <-updateResultCh
			s.EqualValues("success-result-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updateResult.GetOutcome().GetSuccess()))
			s.EqualValues(0, res.NewTask.ResetHistoryEventId)

			s.Equal(2, wtHandlerCalls)
			s.Equal(2, msgHandlerCalls)

			events := s.GetHistory(s.Namespace().String(), srvUseRunID(tv, tc.useRunID, runID).WorkflowExecution())

			s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 ActivityTaskScheduled
  6 WorkflowTaskScheduled // Speculative WFT was persisted when completed (event 8)
  7 WorkflowTaskStarted
  8 WorkflowTaskCompleted  
  9 WorkflowExecutionUpdateAccepted {"AcceptedRequestSequencingEventId": 6} // WTScheduled event which delivered update to the worker.
 10 WorkflowExecutionUpdateCompleted {"AcceptedEventId": 9}
`, events)
		})
	}
}

func TestSrvUpdateWorkflowFirstNormalScheduledWorkflowTask_AcceptComplete(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)

	testCases := []struct {
		name     string
		useRunID bool
	}{
		{
			name:     "with RunID",
			useRunID: true,
		},
		{
			name:     "without RunID",
			useRunID: false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			tv := testvars.New(s.T())

			runID := s.startWorkflow(tv)

			wtHandlerCalls := 0
			wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
				wtHandlerCalls++
				switch wtHandlerCalls {
				case 1:
					s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted // First normal WT. No speculative WT was created.
`, task.History)
					return s.UpdateAcceptCompleteCommands(tv), nil
				default:
					s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
					return nil, nil
				}
			}

			msgHandlerCalls := 0
			msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
				msgHandlerCalls++
				switch msgHandlerCalls {
				case 1:
					updRequestMsg := task.Messages[0]
					updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

					s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
					s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
					s.EqualValues(2, updRequestMsg.GetEventId())

					return s.UpdateAcceptCompleteMessages(tv, updRequestMsg), nil
				default:
					s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
					return nil, nil
				}
			}

			poller := &srvTaskPoller{
				Client:              s.FrontendClient(),
				Namespace:           s.Namespace().String(),
				TaskQueue:           tv.TaskQueue(),
				Identity:            tv.WorkerIdentity(),
				WorkflowTaskHandler: wtHandler,
				MessageHandler:      msgHandler,
				Logger:              s.Logger,
				T:                   s.T(),
			}

			updateResultCh := s.sendUpdateNoError(srvUseRunID(tv, tc.useRunID, runID))

			// Process update in workflow.
			res, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
			s.NoError(err)
			s.NotNil(res)

			updateResult := <-updateResultCh
			s.EqualValues("success-result-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updateResult.GetOutcome().GetSuccess()))
			s.EqualValues(0, res.NewTask.ResetHistoryEventId)

			s.Equal(1, wtHandlerCalls)
			s.Equal(1, msgHandlerCalls)

			events := s.GetHistory(s.Namespace().String(), srvUseRunID(tv, tc.useRunID, runID).WorkflowExecution())

			s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowExecutionUpdateAccepted {"AcceptedRequestSequencingEventId": 2} // WTScheduled event which delivered update to the worker.
  6 WorkflowExecutionUpdateCompleted {"AcceptedEventId": 5}
`, events)
		})
	}
}

func TestSrvUpdateWorkflowNormalScheduledWorkflowTask_AcceptComplete(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)

	testCases := []struct {
		name     string
		useRunID bool
	}{
		{
			name:     "with RunID",
			useRunID: true,
		},
		{
			name:     "without RunID",
			useRunID: false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			tv := testvars.New(s.T())

			runID := s.startWorkflow(tv)

			wtHandlerCalls := 0
			wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
				wtHandlerCalls++
				switch wtHandlerCalls {
				case 1:
					// Completes first WT with empty command list.
					return nil, nil
				case 2:
					s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowExecutionSignaled
  6 WorkflowTaskScheduled // This WT was already created by signal and no speculative WT was created.
  7 WorkflowTaskStarted`, task.History)
					return s.UpdateAcceptCompleteCommands(tv), nil
				default:
					s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
					return nil, nil
				}
			}

			msgHandlerCalls := 0
			msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
				msgHandlerCalls++
				switch msgHandlerCalls {
				case 1:
					return nil, nil
				case 2:
					s.Require().True(len(task.Messages) > 0, "Task has no messages", task)
					updRequestMsg := task.Messages[0]
					updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

					s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
					s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
					s.EqualValues(6, updRequestMsg.GetEventId())

					return s.UpdateAcceptCompleteMessages(tv, updRequestMsg), nil
				default:
					s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
					return nil, nil
				}
			}

			poller := &srvTaskPoller{
				Client:              s.FrontendClient(),
				Namespace:           s.Namespace().String(),
				TaskQueue:           tv.TaskQueue(),
				Identity:            tv.WorkerIdentity(),
				WorkflowTaskHandler: wtHandler,
				MessageHandler:      msgHandler,
				Logger:              s.Logger,
				T:                   s.T(),
			}

			// Drain first WT.
			_, err := poller.PollAndProcessWorkflowTask()
			s.NoError(err)

			// Send signal to schedule new WT.
			err = s.SendSignal(s.Namespace().String(), tv.WorkflowExecution(), tv.Any().String(), tv.Any().Payloads(), tv.Any().String())
			s.NoError(err)

			updateResultCh := s.sendUpdateNoError(srvUseRunID(tv, tc.useRunID, runID))

			// Process update in workflow. It will be attached to existing WT.
			res, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
			s.NoError(err)
			s.NotNil(res)

			updateResult := <-updateResultCh
			s.EqualValues("success-result-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updateResult.GetOutcome().GetSuccess()))
			s.EqualValues(0, res.NewTask.ResetHistoryEventId)

			s.Equal(2, wtHandlerCalls)
			s.Equal(2, msgHandlerCalls)

			events := s.GetHistory(s.Namespace().String(), srvUseRunID(tv, tc.useRunID, runID).WorkflowExecution())

			s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowExecutionSignaled
  6 WorkflowTaskScheduled
  7 WorkflowTaskStarted
  8 WorkflowTaskCompleted
  9 WorkflowExecutionUpdateAccepted {"AcceptedRequestSequencingEventId": 6} // WTScheduled event which delivered update to the worker.
 10 WorkflowExecutionUpdateCompleted {"AcceptedEventId": 9}
`, events)
		})
	}
}

func TestSrvUpdateWorkflowFirstNormalScheduledWorkflowTask_Reject(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())

	s.startWorkflow(tv)

	wtHandlerCalls := 0
	wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
		wtHandlerCalls++
		switch wtHandlerCalls {
		case 1:
			s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted`, task.History)
			return nil, nil
		default:
			s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
			return nil, nil
		}
	}

	msgHandlerCalls := 0
	msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
		msgHandlerCalls++
		switch msgHandlerCalls {
		case 1:
			updRequestMsg := task.Messages[0]
			updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

			s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
			s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
			s.EqualValues(2, updRequestMsg.GetEventId())

			return s.UpdateRejectMessages(tv, updRequestMsg), nil
		default:
			s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
			return nil, nil
		}
	}

	poller := &srvTaskPoller{
		Client:              s.FrontendClient(),
		Namespace:           s.Namespace().String(),
		TaskQueue:           tv.TaskQueue(),
		Identity:            tv.WorkerIdentity(),
		WorkflowTaskHandler: wtHandler,
		MessageHandler:      msgHandler,
		Logger:              s.Logger,
		T:                   s.T(),
	}

	updateResultCh := s.sendUpdateNoError(tv)

	// Process update in workflow.
	res, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	updateResp := res.NewTask
	updateResult := <-updateResultCh
	s.Equal("rejection-of-"+tv.UpdateID(), updateResult.GetOutcome().GetFailure().GetMessage())
	s.EqualValues(0, updateResp.ResetHistoryEventId)

	s.Equal(1, wtHandlerCalls)
	s.Equal(1, msgHandlerCalls)

	events := s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())

	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled // First normal WT was scheduled before update and therefore all 3 events have to be written even if update was rejected.
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted // Empty completed WT. No new events were created after it.
`, events)
}

func TestSrvUpdateWorkflowEmptySpeculativeWorkflowTask_Reject(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())

	s.startWorkflow(tv)

	_, err := s.TaskPoller().PollAndHandleWorkflowTask(tv, taskpoller.DrainWorkflowTask)
	s.NoError(err)

	updateResultCh := s.sendUpdateNoError(tv)

	// Process update in workflow.
	res, err := s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			s.EqualHistory(`
			 1 WorkflowExecutionStarted
			 2 WorkflowTaskScheduled
			 3 WorkflowTaskStarted
			 4 WorkflowTaskCompleted
			 5 WorkflowTaskScheduled // Speculative WT.
			 6 WorkflowTaskStarted
			`, task.History)

			updRequestMsg := task.Messages[0]
			updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

			s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
			s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
			s.EqualValues(5, updRequestMsg.GetEventId())

			return &workflowservice.RespondWorkflowTaskCompletedRequest{
				Messages: s.UpdateRejectMessages(tv, updRequestMsg),
			}, nil
		})
	s.NoError(err)
	updateResult := <-updateResultCh
	s.Equal("rejection-of-"+tv.UpdateID(), updateResult.GetOutcome().GetFailure().GetMessage())
	s.EqualValues(3, res.ResetHistoryEventId)

	// Send signal to create WT.
	err = s.SendSignal(s.Namespace().String(), tv.WorkflowExecution(), tv.Any().String(), tv.Any().Payloads(), tv.Any().String())
	s.NoError(err)

	// Process signal and complete workflow.
	res, err = s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			s.EqualHistory(`
			 1 WorkflowExecutionStarted
			 2 WorkflowTaskScheduled
			 3 WorkflowTaskStarted
			 4 WorkflowTaskCompleted
			 5 WorkflowExecutionSignaled // Speculative WT was dropped and history starts from 5 again.
			 6 WorkflowTaskScheduled
			 7 WorkflowTaskStarted`, task.History)

			return &workflowservice.RespondWorkflowTaskCompletedRequest{
				Commands: []*commandpb.Command{
					{
						CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
						Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
							CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{},
						},
					},
				},
			}, nil
		})
	s.NoError(err)
	s.NotNil(res)

	events := s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
	 1 WorkflowExecutionStarted
	 2 WorkflowTaskScheduled
	 3 WorkflowTaskStarted
	 4 WorkflowTaskCompleted
	 5 WorkflowExecutionSignaled // Speculative WT is not present in the history.
	 6 WorkflowTaskScheduled
	 7 WorkflowTaskStarted
	 8 WorkflowTaskCompleted
	 9 WorkflowExecutionCompleted
	`, events)
}

func TestSrvUpdateWorkflowNotEmptySpeculativeWorkflowTask_Reject(t *testing.T) {
	t.Skip("temporalcompat: rejecting an update on a non-empty speculative workflow task drops the task instead of persisting it")
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())

	s.startWorkflow(tv)

	wtHandlerCalls := 0
	wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
		wtHandlerCalls++
		switch wtHandlerCalls {
		case 1:
			return []*commandpb.Command{{
				CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
				Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
					ActivityId:             tv.ActivityID(),
					ActivityType:           tv.ActivityType(),
					TaskQueue:              tv.TaskQueue(),
					ScheduleToCloseTimeout: tv.Any().InfiniteTimeout(),
				}},
			}}, nil
		case 2:
			s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 ActivityTaskScheduled
  6 WorkflowTaskScheduled // Speculative WFT will be written to the history because there is ActivityTaskScheduled(5) event.
  7 WorkflowTaskStarted
`, task.History)
			return nil, nil
		case 3:
			s.EqualHistory(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 ActivityTaskScheduled
  6 WorkflowTaskScheduled
  7 WorkflowTaskStarted
  8 WorkflowTaskCompleted // Empty speculative WFT was written to the history because it shipped events.
  9 ActivityTaskStarted
 10 ActivityTaskCompleted
 11 WorkflowTaskScheduled
 12 WorkflowTaskStarted
`, task.History)
			return []*commandpb.Command{{
				CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
				Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
			}}, nil
		default:
			s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
			return nil, nil
		}
	}

	msgHandlerCalls := 0
	msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
		msgHandlerCalls++
		switch msgHandlerCalls {
		case 1:
			return nil, nil
		case 2:
			updRequestMsg := task.Messages[0]
			updRequest := srvUnmarshalAny[*updatepb.Request](s.T(), updRequestMsg.GetBody())

			s.Equal("args-value-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updRequest.GetInput().GetArgs()))
			s.Equal(tv.HandlerName(), updRequest.GetInput().GetName())
			s.EqualValues(6, updRequestMsg.GetEventId())

			return s.UpdateRejectMessages(tv, updRequestMsg), nil
		case 3:
			return nil, nil
		default:
			s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
			return nil, nil
		}
	}

	atHandler := func(task *workflowservice.PollActivityTaskQueueResponse) (*commonpb.Payloads, bool, error) {
		return tv.Any().Payloads(), false, nil
	}

	poller := &srvTaskPoller{
		Client:              s.FrontendClient(),
		Namespace:           s.Namespace().String(),
		TaskQueue:           tv.TaskQueue(),
		Identity:            tv.WorkerIdentity(),
		WorkflowTaskHandler: wtHandler,
		MessageHandler:      msgHandler,
		ActivityTaskHandler: atHandler,
		Logger:              s.Logger,
		T:                   s.T(),
	}

	// Drain first WT.
	_, err := poller.PollAndProcessWorkflowTask()
	s.NoError(err)

	updateResultCh := s.sendUpdateNoError(tv)

	// Process update in workflow.
	res, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	s.NotNil(res)
	updateResult := <-updateResultCh
	s.Equal("rejection-of-"+tv.UpdateID(), updateResult.GetOutcome().GetFailure().GetMessage())
	s.EqualValues(0, res.NewTask.ResetHistoryEventId, "no reset of event ID should happened after update rejection if it was delivered with normal workflow task")

	err = poller.PollAndProcessActivityTask(false)
	s.NoError(err)

	// Complete workflow.
	res, err = poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	s.NotNil(res)

	s.Equal(3, wtHandlerCalls)
	s.Equal(3, msgHandlerCalls)

	events := s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 ActivityTaskScheduled
  6 WorkflowTaskScheduled // Speculative WFT (6-8) presents in the history even though update was rejected.
  7 WorkflowTaskStarted
  8 WorkflowTaskCompleted
  9 ActivityTaskStarted
 10 ActivityTaskCompleted
 11 WorkflowTaskScheduled
 12 WorkflowTaskStarted
 13 WorkflowTaskCompleted
 14 WorkflowExecutionCompleted`, events)
}

func TestSrvUpdateWorkflowCompletedWorkflow(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)

	s.Run("receive outcome from completed Update", func() {
		tv := testvars.New(s.T())
		s.startWorkflow(tv)

		wtHandlerCalls := 0
		wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
			wtHandlerCalls++
			switch wtHandlerCalls {
			case 1:
				// Completes first WT with empty command list.
				return nil, nil
			case 2:
				res := s.UpdateAcceptCompleteCommands(tv)
				res = append(res, &commandpb.Command{
					CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
					Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
				})
				return res, nil
			default:
				s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
				return nil, nil
			}
		}

		msgHandlerCalls := 0
		msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
			msgHandlerCalls++
			switch msgHandlerCalls {
			case 1:
				return nil, nil
			case 2:
				return s.UpdateAcceptCompleteMessages(tv, task.Messages[0]), nil
			default:
				s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
				return nil, nil
			}
		}

		poller := &srvTaskPoller{
			Client:              s.FrontendClient(),
			Namespace:           s.Namespace().String(),
			TaskQueue:           tv.TaskQueue(),
			Identity:            tv.WorkerIdentity(),
			WorkflowTaskHandler: wtHandler,
			MessageHandler:      msgHandler,
			Logger:              s.Logger,
			T:                   s.T(),
		}

		// Drain first WT.
		_, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
		s.NoError(err)

		// Send Update request.
		updateResultCh := s.sendUpdateNoError(tv)

		// Complete Update and Workflow.
		_, err = poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
		s.NoError(err)

		// Receive Update result.
		updateResult1 := <-updateResultCh
		s.NotNil(updateResult1.GetOutcome().GetSuccess())

		// Send same Update request again, receiving the same Update result.
		updateResultCh = s.sendUpdateNoError(tv)
		updateResult2 := <-updateResultCh
		s.EqualValues(updateResult1, updateResult2)
	})

	s.Run("receive update failure from accepted Update", func() {
		tv := testvars.New(s.T())
		s.startWorkflow(tv)

		wtHandlerCalls := 0
		wtHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
			wtHandlerCalls++
			switch wtHandlerCalls {
			case 1:
				// Completes first WT with empty command list.
				return nil, nil
			case 2:
				res := s.UpdateAcceptCommands(tv)
				res = append(res, &commandpb.Command{
					CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
					Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
				})
				return res, nil
			default:
				s.Failf("wtHandler called too many times", "wtHandler shouldn't be called %d times", wtHandlerCalls)
				return nil, nil
			}
		}

		msgHandlerCalls := 0
		msgHandler := func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
			msgHandlerCalls++
			switch msgHandlerCalls {
			case 1:
				return nil, nil
			case 2:
				return s.UpdateAcceptMessages(tv, task.Messages[0]), nil
			default:
				s.Failf("msgHandler called too many times", "msgHandler shouldn't be called %d times", msgHandlerCalls)
				return nil, nil
			}
		}

		poller := &srvTaskPoller{
			Client:              s.FrontendClient(),
			Namespace:           s.Namespace().String(),
			TaskQueue:           tv.TaskQueue(),
			Identity:            tv.WorkerIdentity(),
			WorkflowTaskHandler: wtHandler,
			MessageHandler:      msgHandler,
			Logger:              s.Logger,
			T:                   s.T(),
		}

		// Drain first WT.
		_, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
		s.NoError(err)

		// Send Update request.
		updateResultCh := s.sendUpdate(testcore.NewContext(), tv)

		// Accept Update and complete Workflow.
		_, err = poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
		s.NoError(err)

		// Receive Update result.
		updateResult1 := <-updateResultCh
		s.NoError(updateResult1.err)
		s.Equal("Workflow Update failed because the Workflow completed before the Update completed.", updateResult1.response.GetOutcome().GetFailure().GetMessage())

		// Send same Update request again, receiving the same failure.
		updateResultCh = s.sendUpdate(testcore.NewContext(), tv)
		updateResult2 := <-updateResultCh
		s.NoError(updateResult2.err)
		s.Equal("Workflow Update failed because the Workflow completed before the Update completed.", updateResult2.response.GetOutcome().GetFailure().GetMessage())
	})
}

func TestSrvUpdateWorkflowLastWorkflowTask_HasUpdateMessage(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())
	s.startWorkflow(tv)

	poller := &srvTaskPoller{
		Client:    s.FrontendClient(),
		Namespace: s.Namespace().String(),
		TaskQueue: tv.TaskQueue(),
		Identity:  tv.WorkerIdentity(),
		WorkflowTaskHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
			completeWorkflowCommand := &commandpb.Command{
				CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
				Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
					CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
						Result: tv.Any().Payloads(),
					},
				},
			}
			return append(s.UpdateAcceptCommands(tv), completeWorkflowCommand), nil
		},
		MessageHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
			return s.UpdateAcceptMessages(tv, task.Messages[0]), nil
		},
		Logger: s.Logger,
		T:      s.T(),
	}

	updateResultCh := s.sendUpdateNoErrorWaitPolicyAccepted(tv)
	_, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	updateResult := <-updateResultCh
	s.Equal(enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED, updateResult.GetStage())
	s.Equal("Workflow Update failed because the Workflow completed before the Update completed.", updateResult.GetOutcome().GetFailure().GetMessage())

	s.EqualHistoryEvents(`
	1 WorkflowExecutionStarted
	2 WorkflowTaskScheduled
	3 WorkflowTaskStarted
	4 WorkflowTaskCompleted
	5 WorkflowExecutionUpdateAccepted
	6 WorkflowExecutionCompleted
	`, s.GetHistory(s.Namespace().String(), tv.WorkflowExecution()))
}

func TestSrvUpdateWorkflowUpdatesAreSentToWorkerInOrderOfAdmission(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)

	// If our implementation is not in fact ordering updates correctly, then it may be ordering them
	// non-deterministically. This number should be high enough that the false-negative rate of the test is low, but
	// must not exceed our limit on number of in-flight updates. If we were picking a random ordering then the
	// false-negative rate would be 1/(nUpdates!).
	nUpdates := 10

	tv := testvars.New(s.T())
	s.startWorkflow(tv)
	for i := 0; i < nUpdates; i++ {
		// Sequentially send updates one by one.
		s.sendUpdateNoError(tv.WithUpdateIDNumber(i))
	}

	wtHandlerCalls := 0
	msgHandlerCalls := 0
	poller := &srvTaskPoller{
		Client:    s.FrontendClient(),
		Namespace: s.Namespace().String(),
		TaskQueue: tv.TaskQueue(),
		Identity:  tv.WorkerIdentity(),
		WorkflowTaskHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
			msgHandlerCalls++
			commands := make([]*commandpb.Command, 0, 2*len(task.Messages))
			for i := range task.Messages {
				commands = append(commands, s.UpdateAcceptCompleteCommands(tv.WithMessageIDNumber(i))...)
			}
			return commands, nil
		},
		MessageHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
			wtHandlerCalls++
			s.Len(task.Messages, nUpdates)
			messages := make([]*protocolpb.Message, 0, 2*len(task.Messages))
			// Updates were sent in sequential order of updateId => messages must be ordered in the same way.
			for i, m := range task.Messages {
				s.Equal(tv.WithUpdateIDNumber(i).UpdateID(), m.ProtocolInstanceId)
				messages = append(messages, s.UpdateAcceptCompleteMessages(tv.WithMessageIDNumber(i), m)...)
			}
			return messages, nil
		},
		Logger: s.Logger,
		T:      s.T(),
	}
	_, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	s.Equal(1, wtHandlerCalls)
	s.Equal(1, msgHandlerCalls)

	expectedHistory := `
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
`
	for i := 0; i < nUpdates; i++ {
		tvi := tv.WithUpdateIDNumber(i)
		expectedHistory += fmt.Sprintf(`
  %d WorkflowExecutionUpdateAccepted {"AcceptedRequest":{"Meta": {"UpdateId": "%s"}}}
  %d WorkflowExecutionUpdateCompleted {"Meta": {"UpdateId": "%s"}}`,
			5+2*i, tvi.UpdateID(),
			6+2*i, tvi.UpdateID())
	}

	history := s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(expectedHistory, history)
}

func TestSrvUpdateWorkflowWaitAccepted_GotCompleted(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())
	s.startWorkflow(tv)

	poller := &srvTaskPoller{
		Client:    s.FrontendClient(),
		Namespace: s.Namespace().String(),
		TaskQueue: tv.TaskQueue(),
		Identity:  tv.WorkerIdentity(),
		WorkflowTaskHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error) {
			return s.UpdateAcceptCompleteCommands(tv), nil
		},
		MessageHandler: func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error) {
			return s.UpdateAcceptCompleteMessages(tv, task.Messages[0]), nil
		},
		Logger: s.Logger,
		T:      s.T(),
	}

	// Send Update with intent to wait for Accepted stage only,
	updateResultCh := s.sendUpdateNoErrorWaitPolicyAccepted(tv)
	_, err := poller.PollAndProcessWorkflowTask(testcore.WithoutRetries)
	s.NoError(err)
	updateResult := <-updateResultCh
	// but Update was accepted and completed on the same WFT, and outcome was returned.
	s.Equal(enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_COMPLETED, updateResult.GetStage())
	s.EqualValues("success-result-of-"+tv.UpdateID(), testcore.DecodeString(s.T(), updateResult.GetOutcome().GetSuccess()))

	s.EqualHistoryEvents(`
	1 WorkflowExecutionStarted
	2 WorkflowTaskScheduled
	3 WorkflowTaskStarted
	4 WorkflowTaskCompleted
	5 WorkflowExecutionUpdateAccepted
	6 WorkflowExecutionUpdateCompleted
	`, s.GetHistory(s.Namespace().String(), tv.WorkflowExecution()))
}

func TestSrvUpdateWorkflowSpeculativeWorkflowTask_Fail(t *testing.T) {
	t.Skip("temporalcompat: a bad update message fails the speculative workflow task but does not abort the admitted update")
	t.Parallel()
	s := newSrvSuite(t, nil)
	tv := testvars.New(s.T())

	s.startWorkflow(tv)

	_, err := s.TaskPoller().PollAndHandleWorkflowTask(tv, taskpoller.DrainWorkflowTask)
	s.NoError(err)

	timeoutCtx, cancel := context.WithTimeout(testcore.NewContext(), 2*time.Second)
	defer cancel()
	updateResultCh := s.sendUpdate(timeoutCtx, tv)

	// Try to accept update in workflow: get malformed response.
	_, err = s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			s.EqualHistory(`
			  1 WorkflowExecutionStarted
			  2 WorkflowTaskScheduled
			  3 WorkflowTaskStarted
			  4 WorkflowTaskCompleted
			  5 WorkflowTaskScheduled // Speculative WT.
			  6 WorkflowTaskStarted
			`, task.History)

			updRequestMsg := task.Messages[0]
			return &workflowservice.RespondWorkflowTaskCompletedRequest{
				Commands: s.UpdateAcceptCommands(tv),
				// Emulate bug in worker/SDK update handler code. Return malformed acceptance response.
				Messages: []*protocolpb.Message{
					{
						Id:                 tv.MessageID() + "_update-accepted",
						ProtocolInstanceId: tv.Any().String(),
						SequencingId:       nil,
						Body: protoutils.MarshalAny(s.T(), &updatepb.Acceptance{
							AcceptedRequestMessageId:         updRequestMsg.GetId(),
							AcceptedRequestSequencingEventId: updRequestMsg.GetEventId(),
							AcceptedRequest:                  nil, // must not be nil!
						}),
					},
				},
			}, nil
		})
	s.Error(err)
	s.Contains(err.Error(), "wasn't found")

	// Update is aborted, speculative WFT failure is recorded into the history.
	updateResult := <-updateResultCh
	var wfNotReady *serviceerror.WorkflowNotReady
	s.ErrorAs(updateResult.err, &wfNotReady)
	s.Contains(updateResult.err.Error(), "Unable to perform workflow execution update due to unexpected workflow task failure.")

	// New transient WFT is created, but it is not shown in the history.
	events := s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowTaskScheduled
  6 WorkflowTaskStarted
  7 WorkflowTaskFailed`, events)

	// Send Update again. It will be delivered on existing transient WFT.
	updateResultCh = s.sendUpdate(timeoutCtx, tv)

	// Try to accept 2nd update in workflow: get error. Poller will fail WFT, but the registry won't be cleared and Update won't be aborted.
	_, err = s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			s.EqualHistory(`
			  1 WorkflowExecutionStarted
			  2 WorkflowTaskScheduled
			  3 WorkflowTaskStarted
			  4 WorkflowTaskCompleted
			  5 WorkflowTaskScheduled
			  6 WorkflowTaskStarted
			  7 WorkflowTaskFailed
			  8 WorkflowTaskScheduled // Transient WFT
			  9 WorkflowTaskStarted`, task.History)

			updRequestMsg := task.Messages[0]
			s.EqualValues(8, updRequestMsg.GetEventId())
			// Returning error will cause the poller to fail WFT.
			return nil, errors.New("malformed request")
		})
	// The error is from RespondWorkflowTaskFailed, which should go w/o error.
	s.NoError(err)

	// Update timed out, but stays in the registry and will be delivered again on the new transient WFT.
	updateResult = <-updateResultCh
	s.Error(updateResult.err)
	s.True(srvCommon.IsContextDeadlineExceededErr(updateResult.err), "UpdateWorkflowExecution must timeout after 2 seconds")
	s.Nil(updateResult.response)

	// This WFT failure wasn't recorded because WFT was transient.
	events = s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowTaskScheduled
  6 WorkflowTaskStarted
  7 WorkflowTaskFailed`, events)

	// Try to accept 2nd update in workflow 2nd time: get error. Poller will fail WT. Update is not aborted.
	_, err = s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			// 1st attempt UpdateWorkflowExecution call has timed out but the
			// update is still running
			updRequestMsg := task.Messages[0]
			s.EqualValues(8, updRequestMsg.GetEventId())
			// Fail WT one more time. This is transient WT and shouldn't appear in the history.
			// Returning error will cause the poller to fail WT.
			return nil, errors.New("malformed request")
		})
	// The error is from RespondWorkflowTaskFailed, which should go w/o error.
	s.NoError(err)

	events = s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowTaskScheduled
  6 WorkflowTaskStarted
  7 WorkflowTaskFailed`, events)

	// Complete Update and workflow.
	_, err = s.TaskPoller().PollAndHandleWorkflowTask(tv,
		func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
			s.EqualHistory(`
			  1 WorkflowExecutionStarted
			  2 WorkflowTaskScheduled
			  3 WorkflowTaskStarted
			  4 WorkflowTaskCompleted
			  5 WorkflowTaskScheduled
			  6 WorkflowTaskStarted
			  7 WorkflowTaskFailed
			  8 WorkflowTaskScheduled // Transient WFT
			  9 WorkflowTaskStarted`, task.History)

			return &workflowservice.RespondWorkflowTaskCompletedRequest{
				Messages: s.UpdateAcceptCompleteMessages(tv, task.Messages[0]),
				Commands: append(s.UpdateAcceptCompleteCommands(tv), &commandpb.Command{
					CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
					Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
				}),
			}, nil
		})
	s.NoError(err)

	events = s.GetHistory(s.Namespace().String(), tv.WorkflowExecution())
	s.EqualHistoryEvents(`
  1 WorkflowExecutionStarted
  2 WorkflowTaskScheduled
  3 WorkflowTaskStarted
  4 WorkflowTaskCompleted
  5 WorkflowTaskScheduled
  6 WorkflowTaskStarted
  7 WorkflowTaskFailed
  8 WorkflowTaskScheduled
  9 WorkflowTaskStarted
 10 WorkflowTaskCompleted // Transient WFT was completed successfully and ended up in the history.
 11 WorkflowExecutionUpdateAccepted
 12 WorkflowExecutionUpdateCompleted
 13 WorkflowExecutionCompleted`, events)
}
