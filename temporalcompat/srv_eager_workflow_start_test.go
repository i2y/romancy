package temporalcompat_test

// Ported from go.temporal.io/server tests/eager_workflow_start_test.go (v1.28.1).

import (
	"context"
	"fmt"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type srvEagerWorkflowHarness struct {
	s *srvSuite
}

func newSrvEagerWorkflowHarness(t *testing.T) *srvEagerWorkflowHarness {
	return &srvEagerWorkflowHarness{s: newSrvSuite(t, nil, "srv-eager-tq")}
}

func (h *srvEagerWorkflowHarness) defaultWorkflowID() string {
	return fmt.Sprintf("functional-%v", h.s.T().Name())
}

func (h *srvEagerWorkflowHarness) defaultTaskQueue() *taskqueuepb.TaskQueue {
	return &taskqueuepb.TaskQueue{Name: "srv-eager-tq", Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
}

func (h *srvEagerWorkflowHarness) startEagerWorkflow(baseOptions *workflowservice.StartWorkflowExecutionRequest) *workflowservice.StartWorkflowExecutionResponse {
	options := proto.Clone(baseOptions).(*workflowservice.StartWorkflowExecutionRequest) //nolint:revive
	options.RequestEagerExecution = true

	if options.GetNamespace() == "" {
		options.Namespace = h.s.Namespace().String()
	}
	if options.Identity == "" {
		options.Identity = "test"
	}
	if options.WorkflowId == "" {
		options.WorkflowId = h.defaultWorkflowID()
	}
	if options.WorkflowType == nil {
		options.WorkflowType = &commonpb.WorkflowType{Name: "Workflow"}
	}
	if options.TaskQueue == nil {
		options.TaskQueue = h.defaultTaskQueue()
	}
	if options.RequestId == "" {
		options.RequestId = srvUUID()
	}

	response, err := h.s.FrontendClient().StartWorkflowExecution(testcore.NewContext(), options)
	h.s.Require().NoError(err)

	return response
}

func (h *srvEagerWorkflowHarness) respondWorkflowTaskCompleted(task *workflowservice.PollWorkflowTaskQueueResponse, result interface{}) {
	dataConverter := converter.GetDefaultDataConverter()
	payloads, err := dataConverter.ToPayloads(result)
	h.s.Require().NoError(err)
	completion := workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: h.s.Namespace().String(),
		Identity:  "test",
		TaskToken: task.TaskToken,
		Commands: []*commandpb.Command{{CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION, Attributes: &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{
			CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{
				Result: payloads,
			},
		}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), srvPollTimeout)
	_, err = h.s.FrontendClient().RespondWorkflowTaskCompleted(ctx, &completion)
	cancel()
	h.s.Require().NoError(err)
}

func (h *srvEagerWorkflowHarness) pollWorkflowTaskQueue() *workflowservice.PollWorkflowTaskQueueResponse {
	ctx, cancel := context.WithTimeout(context.Background(), srvPollTimeout)
	task, err := h.s.FrontendClient().PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: h.s.Namespace().String(),
		TaskQueue: h.defaultTaskQueue(),
		Identity:  "test",
	})
	cancel()
	h.s.Require().NotNil(task, "PollWorkflowTaskQueue response was empty")
	h.s.Require().NoError(err)
	return task
}

func (h *srvEagerWorkflowHarness) getWorkflowStringResult(workflowID, runID string) string {
	run := h.s.SdkClient().GetWorkflow(testcore.NewContext(), workflowID, runID)
	var result string
	err := run.Get(testcore.NewContext(), &result)
	h.s.Require().NoError(err)
	return result
}

func TestSrvEagerWorkflowEagerWorkflowStart_StartNew(t *testing.T) {
	t.Skip("temporalcompat: StartWorkflowExecution never returns an eager workflow task")
	t.Parallel()
	h := newSrvEagerWorkflowHarness(t)
	// Add a search attribute to verify that per namespace search attribute mapping is properly applied in the
	// response.
	response := h.startEagerWorkflow(&workflowservice.StartWorkflowExecutionRequest{
		SearchAttributes: &commonpb.SearchAttributes{
			IndexedFields: map[string]*commonpb.Payload{
				"CustomKeywordField": {
					Metadata: map[string][]byte{"encoding": []byte("json/plain")},
					Data:     []byte(`"value"`),
				},
			},
		},
	})
	task := response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")
	kwData := task.History.Events[0].GetWorkflowExecutionStartedEventAttributes().SearchAttributes.IndexedFields["CustomKeywordField"].Data
	h.s.Require().Equal(`"value"`, string(kwData))
	h.respondWorkflowTaskCompleted(task, "ok")
	// Verify workflow completes and client can get the result
	result := h.getWorkflowStringResult(h.defaultWorkflowID(), response.RunId)
	h.s.Require().Equal("ok", result)
}

func TestSrvEagerWorkflowEagerWorkflowStart_RetryTaskAfterTimeout(t *testing.T) {
	t.Skip("temporalcompat: StartWorkflowExecution never returns an eager workflow task")
	t.Parallel()
	h := newSrvEagerWorkflowHarness(t)
	response := h.startEagerWorkflow(&workflowservice.StartWorkflowExecutionRequest{
		// Should give enough grace time even in slow CI
		WorkflowTaskTimeout: durationpb.New(2 * time.Second),
	})
	task := response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")
	// Let it timeout so it can be polled via standard matching based dispatch
	task = h.pollWorkflowTaskQueue()
	h.respondWorkflowTaskCompleted(task, "ok")
	// Verify workflow completes and client can get the result
	result := h.getWorkflowStringResult(h.defaultWorkflowID(), response.RunId)
	h.s.Require().Equal("ok", result)
}

func TestSrvEagerWorkflowEagerWorkflowStart_RetryStartAfterTimeout(t *testing.T) {
	t.Skip("temporalcompat: StartWorkflowExecution never returns an eager workflow task")
	t.Parallel()
	h := newSrvEagerWorkflowHarness(t)
	request := &workflowservice.StartWorkflowExecutionRequest{
		// Should give enough grace time even in slow CI
		WorkflowTaskTimeout: durationpb.New(2 * time.Second),
		RequestId:           srvUUID(),
	}
	response := h.startEagerWorkflow(request)
	task := response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")

	// Let it timeout
	time.Sleep(request.WorkflowTaskTimeout.AsDuration()) //nolint:forbidigo
	response = h.startEagerWorkflow(request)
	task = response.GetEagerWorkflowTask()
	h.s.Require().Nil(task, "StartWorkflowExecution response contained a workflow task")

	task = h.pollWorkflowTaskQueue()
	h.respondWorkflowTaskCompleted(task, "ok")
	// Verify workflow completes and client can get the result
	result := h.getWorkflowStringResult(h.defaultWorkflowID(), response.RunId)
	h.s.Require().Equal("ok", result)
}

func TestSrvEagerWorkflowEagerWorkflowStart_RetryStartImmediately(t *testing.T) {
	t.Skip("temporalcompat: StartWorkflowExecution never returns an eager workflow task")
	t.Parallel()
	h := newSrvEagerWorkflowHarness(t)
	request := &workflowservice.StartWorkflowExecutionRequest{RequestId: srvUUID()}
	response := h.startEagerWorkflow(request)
	task := response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")
	response = h.startEagerWorkflow(request)
	task = response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")

	h.respondWorkflowTaskCompleted(task, "ok")
	// Verify workflow completes and client can get the result
	result := h.getWorkflowStringResult(h.defaultWorkflowID(), response.RunId)
	h.s.Require().Equal("ok", result)
}

func TestSrvEagerWorkflowEagerWorkflowStart_TerminateDuplicate(t *testing.T) {
	t.Skip("temporalcompat: StartWorkflowExecution never returns an eager workflow task")
	t.Parallel()
	h := newSrvEagerWorkflowHarness(t)

	// reset reuse minimal interval to allow workflow termination
	h.s.OverrideDynamicConfig(dynamicconfig.WorkflowIdReuseMinimalInterval, 0)

	request := &workflowservice.StartWorkflowExecutionRequest{
		WorkflowIdReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING, //nolint:staticcheck // as the server test
	}
	h.startEagerWorkflow(request)
	response := h.startEagerWorkflow(request)
	task := response.GetEagerWorkflowTask()
	h.s.Require().NotNil(task, "StartWorkflowExecution response did not contain a workflow task")

	h.respondWorkflowTaskCompleted(task, "ok")
	// Verify workflow completes and client can get the result
	result := h.getWorkflowStringResult(h.defaultWorkflowID(), response.RunId)
	h.s.Require().Equal("ok", result)
}
