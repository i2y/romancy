package temporalcompat_test

// The compact-history assertion helpers in this file are adapted from
// go.temporal.io/server/common/testing/historyrequire (MIT license), and the
// poller is a port of the parts of go.temporal.io/server/tests/testcore's
// TaskPoller used by the ported functional tests.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	googleuuid "github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	querypb "go.temporal.io/api/query/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/temporalcompat"
)

const (
	srvPollTimeout = 3 * time.Second
	srvRPCTimeout  = 90 * time.Second
)

// --- small compatibility shims ----------------------------------------------
//
// The server tests spell a few helpers as package functions (payloads,
// payload, convert, tag, uuid, testcore and rpc). These values keep the ported
// bodies close to the server originals; their implementations use only the
// public SDK/API surface.

func srvUUID() string { return googleuuid.NewString() }

var payloads = srvPayloadsShim{}

type srvPayloadsShim struct{}

func srvMustPayloads(values ...any) *commonpb.Payloads {
	ps, err := converter.GetDefaultDataConverter().ToPayloads(values...)
	if err != nil {
		panic(err)
	}
	return ps
}

func (srvPayloadsShim) EncodeString(v string) *commonpb.Payloads { return srvMustPayloads(v) }
func (srvPayloadsShim) EncodeBytes(v []byte) *commonpb.Payloads  { return srvMustPayloads(v) }

var payload = srvPayloadShim{}

type srvPayloadShim struct{}

func (srvPayloadShim) EncodeString(v string) *commonpb.Payload {
	p, err := converter.GetDefaultDataConverter().ToPayload(v)
	if err != nil {
		panic(err)
	}
	return p
}

var convert = srvConvertShim{}

type srvConvertShim struct{}

func (srvConvertShim) Int32ToString(v int32) string { return strconv.FormatInt(int64(v), 10) }

type srvLogField struct{}

type srvLoggerShim struct{}

func (srvLoggerShim) Info(string, ...any)  {}
func (srvLoggerShim) Error(string, ...any) {}
func (srvLoggerShim) Debug(string, ...any) {}
func (srvLoggerShim) Warn(string, ...any)  {}
func (srvLoggerShim) Fatal(string, ...any) {}

var tag = srvTagShim{}

type srvTagShim struct{}

func (srvTagShim) Error(error) srvLogField              { return srvLogField{} }
func (srvTagShim) WorkflowRunID(string) srvLogField     { return srvLogField{} }
func (srvTagShim) WorkflowNamespace(string) srvLogField { return srvLogField{} }
func (srvTagShim) Counter(any) srvLogField              { return srvLogField{} }

var consts = srvConstsShim{
	ErrWorkflowClosing: errors.New("workflow operation can not be applied because workflow is closing"),
	ErrDuplicate:       errors.New("duplicate task"),
}

type srvConstsShim struct {
	ErrWorkflowClosing error
	ErrDuplicate       error
}

var rpc = srvRPCShim{}

type srvRPCShim struct{}

func (srvRPCShim) NewContextWithTimeoutAndVersionHeaders(d time.Duration) (context.Context, context.CancelFunc) {
	if d > srvRPCTimeout {
		d = srvRPCTimeout
	}
	return context.WithTimeout(context.Background(), d)
}

var testcore = srvTestcoreShim{WaitForESToSettle: 300 * time.Millisecond}

type srvTestcoreShim struct {
	WaitForESToSettle time.Duration
}

func (srvTestcoreShim) NewContext() context.Context {
	return srvContextWithTimeout(srvRPCTimeout)
}

// srvContextWithTimeout returns a bounded context in the shape of the server
// harness's NewContext (whose caller does not receive a cancel function).
func srvContextWithTimeout(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	time.AfterFunc(d, cancel)
	return ctx
}

func (srvTestcoreShim) WithDumpHistory(o *srvPollWorkflowTaskOptions)    { o.DumpHistory = true }
func (srvTestcoreShim) WithNoDumpCommands(o *srvPollWorkflowTaskOptions) { o.DumpCommands = false }
func (srvTestcoreShim) WithDropTask(o *srvPollWorkflowTaskOptions)       { o.DropTask = true }
func (srvTestcoreShim) WithPollSticky(o *srvPollWorkflowTaskOptions)     { o.PollSticky = true }
func (srvTestcoreShim) WithRespondSticky(o *srvPollWorkflowTaskOptions)  { o.RespondSticky = true }
func (srvTestcoreShim) WithExpectedAttemptCount(c int) srvPollWorkflowTaskOptionFunc {
	return func(o *srvPollWorkflowTaskOptions) { o.ExpectedAttemptCount = c }
}
func (srvTestcoreShim) WithRetries(c int) srvPollWorkflowTaskOptionFunc {
	return func(o *srvPollWorkflowTaskOptions) { o.Retries = c }
}
func (srvTestcoreShim) WithoutRetries(o *srvPollWorkflowTaskOptions) { o.Retries = 1 }
func (srvTestcoreShim) WithForceNewWorkflowTask(o *srvPollWorkflowTaskOptions) {
	o.ForceNewWorkflowTask = true
}

// --- suite/environment --------------------------------------------------------

type srvNamespace string

func (n srvNamespace) String() string { return string(n) }

type srvSuite struct {
	*require.Assertions
	t      *testing.T
	env    *env
	Logger srvLoggerShim

	taskQueue string
	worker    worker.Worker
	history   srvHistoryRequire
}

func newSrvSuite(t *testing.T, adjust func(*temporalcompat.Options), queues ...string) *srvSuite {
	t.Helper()
	if len(queues) == 0 {
		queues = []string{"srv-tq"}
	}
	// As in the server's suites, the SDK worker's queue is separate from the
	// hard-coded queue a hand poller uses, so an SDK poller never takes the hand
	// poller's tasks.
	const sdkQueue = "srv-sdk-tq"
	allQueues := append(append([]string{}, queues...), sdkQueue)
	e := newEnvWith(t, func(o *temporalcompat.Options) {
		o.ShowInternalErrorDetails = true
		for _, q := range allQueues {
			if q != "" && !slicesContains(o.TaskQueues, q) {
				o.TaskQueues = append(o.TaskQueues, q)
			}
		}
		if adjust != nil {
			adjust(o)
		}
	}, worker.Options{}, nil)

	w := worker.New(e.client, sdkQueue, worker.Options{})
	if err := w.Start(); err != nil {
		t.Fatalf("start SDK worker on %q: %v", sdkQueue, err)
	}
	t.Cleanup(w.Stop)

	return &srvSuite{
		Assertions: require.New(t),
		t:          t,
		env:        e,
		taskQueue:  sdkQueue,
		worker:     w,
		history:    newSrvHistoryRequire(t),
	}
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

func (s *srvSuite) T() *testing.T { return s.t }

func (s *srvSuite) Require() *require.Assertions { return s.Assertions }

func (s *srvSuite) Run(name string, f func()) bool {
	return s.t.Run(name, func(t *testing.T) {
		oldT, oldAssertions, oldHistory := s.t, s.Assertions, s.history
		s.t, s.Assertions, s.history = t, require.New(t), newSrvHistoryRequire(t)
		defer func() { s.t, s.Assertions, s.history = oldT, oldAssertions, oldHistory }()
		f()
	})
}

func (s *srvSuite) FrontendClient() workflowservice.WorkflowServiceClient {
	return s.env.client.WorkflowService()
}

func (s *srvSuite) Namespace() srvNamespace { return srvNamespace(temporalcompat.Namespace) }

// ForeignNamespace has no second namespace behind it. Tests that need one are
// skipped before they use it; this value only keeps the ported shape visible.
func (s *srvSuite) ForeignNamespace() srvNamespace { return "foreign-namespace" }

func (s *srvSuite) SdkClient() client.Client { return s.env.client }
func (s *srvSuite) Worker() worker.Worker    { return s.worker }
func (s *srvSuite) TaskQueue() string        { return s.taskQueue }

func (s *srvSuite) GetHistoryFunc(namespace string, execution *commonpb.WorkflowExecution) func() []*historypb.HistoryEvent {
	return func() []*historypb.HistoryEvent {
		historyResponse, err := s.FrontendClient().GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace:       namespace,
			Execution:       execution,
			MaximumPageSize: 5, // Use small page size to force pagination code path
		})
		require.NoError(s.t, err)

		events := historyResponse.History.Events
		for historyResponse.NextPageToken != nil {
			historyResponse, err = s.FrontendClient().GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
				Namespace:     namespace,
				Execution:     execution,
				NextPageToken: historyResponse.NextPageToken,
			})
			require.NoError(s.t, err)
			events = append(events, historyResponse.History.Events...)
		}

		return events
	}
}

func (s *srvSuite) GetHistory(namespace string, execution *commonpb.WorkflowExecution) []*historypb.HistoryEvent {
	return s.GetHistoryFunc(namespace, execution)()
}

func (s *srvSuite) SendSignal(nsName string, execution *commonpb.WorkflowExecution, signalName string,
	input *commonpb.Payloads, identity string) error {
	_, err := s.FrontendClient().SignalWorkflowExecution(testcore.NewContext(), &workflowservice.SignalWorkflowExecutionRequest{
		Namespace:         nsName,
		WorkflowExecution: execution,
		SignalName:        signalName,
		Input:             input,
		Identity:          identity,
	})
	return err
}

func (s *srvSuite) DecodePayloadsString(ps *commonpb.Payloads) string {
	s.t.Helper()
	var r string
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &r))
	return r
}

func (s *srvSuite) DecodePayloadsInt(ps *commonpb.Payloads) int {
	s.t.Helper()
	var r int
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &r))
	return r
}

func (s *srvSuite) DecodePayloadsByteSliceInt32(ps *commonpb.Payloads) (r int32) {
	s.t.Helper()
	var buf []byte
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &buf))
	s.NoError(binary.Read(bytes.NewReader(buf), binary.LittleEndian, &r))
	return
}

func (s *srvSuite) EqualHistoryEvents(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEvents(expected, actual)
}

func (s *srvSuite) EqualHistoryEventsSuffix(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEventsSuffix(expected, actual)
}

func (s *srvSuite) EqualHistoryEventsPrefix(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEventsPrefix(expected, actual)
}

func (s *srvSuite) ProtoEqual(expected, actual proto.Message) {
	s.t.Helper()
	require.Truef(s.t, proto.Equal(expected, actual), "protobuf messages differ\nexpected: %v\nactual:   %v", expected, actual)
}

func (s *srvSuite) EqualExportedValues(expected, actual any) {
	s.t.Helper()
	ep, eok := expected.(proto.Message)
	ap, aok := actual.(proto.Message)
	if eok && aok {
		require.Truef(s.t, proto.Equal(ep, ap), "protobuf messages differ\nexpected: %v\nactual:   %v", ep, ap)
		return
	}
	require.EqualExportedValues(s.t, expected, actual)
}

// --- testvars subset -----------------------------------------------------------

type srvTestVars struct {
	testName  string
	taskQueue string
	values    map[string]any
	numbers   map[string]int
}

func newSrvTestVars(t *testing.T, taskQueue string) *srvTestVars {
	return &srvTestVars{testName: strings.ReplaceAll(t.Name(), "/", "_"), taskQueue: taskQueue, values: map[string]any{}, numbers: map[string]int{}}
}

func (tv *srvTestVars) unique(key string) string { return tv.testName + "_" + key }

func (tv *srvTestVars) stringValue(key string) string {
	if v, ok := tv.values[key]; ok {
		if n, ok := tv.numbers[key]; ok {
			return fmt.Sprintf("%s_%d", v.(string), n)
		}
		return v.(string)
	}
	v := tv.unique(key)
	tv.values[key] = v
	return v
}

func (tv *srvTestVars) clone() *srvTestVars {
	out := *tv
	out.values = make(map[string]any, len(tv.values))
	for k, v := range tv.values {
		out.values[k] = v
	}
	out.numbers = make(map[string]int, len(tv.numbers))
	for k, v := range tv.numbers {
		out.numbers[k] = v
	}
	return &out
}

func (tv *srvTestVars) WorkflowID() string { return tv.stringValue("workflow_id") }
func (tv *srvTestVars) WorkflowType() *commonpb.WorkflowType {
	return &commonpb.WorkflowType{Name: tv.stringValue("workflow_type")}
}
func (tv *srvTestVars) TaskQueue() *taskqueuepb.TaskQueue {
	name := tv.taskQueue
	if v, ok := tv.values["task_queue"]; ok {
		name = v.(string)
	}
	return &taskqueuepb.TaskQueue{Name: name, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
}
func (tv *srvTestVars) WithTaskQueue(taskQueue string) *srvTestVars {
	out := tv.clone()
	out.values["task_queue"] = taskQueue
	return out
}
func (tv *srvTestVars) WorkerIdentity() string { return tv.stringValue("worker_identity") }
func (tv *srvTestVars) Any() srvAny            { return srvAny{} }

type srvAny struct{}

func (srvAny) Payloads() *commonpb.Payloads { return srvMustPayloads("test") }
func (srvAny) String() string               { return "test" }
func (srvAny) Int() int                     { return 1 }

// --- TaskPoller subset ---------------------------------------------------------

type srvWorkflowTaskHandler func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error)
type srvActivityTaskHandler func(task *workflowservice.PollActivityTaskQueueResponse) (*commonpb.Payloads, bool, error)
type srvQueryHandler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*commonpb.Payloads, error)

type srvTaskPoller struct {
	Client                       workflowservice.WorkflowServiceClient
	Namespace                    string
	TaskQueue                    *taskqueuepb.TaskQueue
	StickyTaskQueue              *taskqueuepb.TaskQueue
	StickyScheduleToStartTimeout time.Duration
	Identity                     string
	WorkflowTaskHandler          srvWorkflowTaskHandler
	ActivityTaskHandler          srvActivityTaskHandler
	QueryHandler                 srvQueryHandler
	Logger                       srvLoggerShim
	T                            *testing.T
}

type srvPollWorkflowTaskOptions struct {
	DumpHistory          bool
	DumpCommands         bool
	DropTask             bool
	PollSticky           bool
	RespondSticky        bool
	ExpectedAttemptCount int
	Retries              int
	ForceNewWorkflowTask bool
	QueryResult          *querypb.WorkflowQueryResult
}

type srvPollWorkflowTaskOptionFunc func(*srvPollWorkflowTaskOptions)

type srvPollWorkflowTaskResponse struct {
	IsQueryTask bool
	NewTask     *workflowservice.RespondWorkflowTaskCompletedResponse
}

var errSrvNoTasks = errors.New("no tasks")

func srvDefaultPollWorkflowTaskOptions() srvPollWorkflowTaskOptions {
	return srvPollWorkflowTaskOptions{
		DumpHistory:          false,
		DumpCommands:         true,
		DropTask:             false,
		PollSticky:           false,
		RespondSticky:        false,
		ExpectedAttemptCount: 1,
		Retries:              5,
		ForceNewWorkflowTask: false,
		QueryResult:          nil,
	}
}

func srvPollCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), srvPollTimeout)
}

func srvIsPollTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded || err.Error() == "context deadline exceeded" || strings.Contains(err.Error(), "RST_STREAM with error code: CANCEL") || status.Code(err) == codes.Canceled
}

func (p *srvTaskPoller) PollAndProcessWorkflowTask(funcs ...srvPollWorkflowTaskOptionFunc) (res srvPollWorkflowTaskResponse, err error) {
	opts := srvDefaultPollWorkflowTaskOptions()
	for _, f := range funcs {
		f(&opts)
	}
	return p.PollAndProcessWorkflowTaskWithOptions(&opts)
}

func (p *srvTaskPoller) pollWorkflowTask(taskQueue *taskqueuepb.TaskQueue) (*workflowservice.PollWorkflowTaskQueueResponse, []*historypb.HistoryEvent, error) {
	ctx, cancel := srvPollCtx()
	defer cancel()
	response, err := p.Client.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: p.Namespace,
		TaskQueue: taskQueue,
		Identity:  p.Identity,
	})
	if err != nil {
		if srvIsPollTimeout(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if response == nil || len(response.TaskToken) == 0 {
		return nil, nil, nil
	}

	var events []*historypb.HistoryEvent
	if response.Query == nil || taskQueue.GetKind() != enumspb.TASK_QUEUE_KIND_STICKY {
		history := response.History
		if history == nil {
			return nil, nil, errors.New("history is nil")
		}
		events = history.Events
		if len(events) == 0 {
			return nil, nil, errors.New("history events are empty")
		}

		nextPageToken := response.NextPageToken
		for nextPageToken != nil {
			resp, err := p.Client.GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
				Namespace:     p.Namespace,
				Execution:     response.WorkflowExecution,
				NextPageToken: nextPageToken,
			})
			if err != nil {
				return nil, nil, err
			}
			events = append(events, resp.History.Events...)
			nextPageToken = resp.NextPageToken
		}
	}
	return response, events, nil
}

func (p *srvTaskPoller) PollAndProcessWorkflowTaskWithOptions(opts *srvPollWorkflowTaskOptions) (res srvPollWorkflowTaskResponse, err error) {
	for attempt := 1; attempt <= opts.Retries; attempt++ {
		taskQueue := p.TaskQueue
		if opts.PollSticky {
			taskQueue = p.StickyTaskQueue
		}

		response, events, err := p.pollWorkflowTask(taskQueue)
		if err != nil {
			return srvPollWorkflowTaskResponse{}, err
		}
		if response == nil {
			continue
		}

		if opts.DropTask {
			return srvPollWorkflowTaskResponse{}, nil
		}

		if opts.DumpHistory {
			fmt.Print(newSrvHistoryRequire(p.T).formatHistoryEvents(events, false), "\n")
		}

		if response.Query != nil {
			blob, err := p.QueryHandler(response)
			completeRequest := &workflowservice.RespondQueryTaskCompletedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
			}
			if err != nil {
				completeRequest.CompletedType = enumspb.QUERY_RESULT_TYPE_FAILED
				completeRequest.ErrorMessage = err.Error()
			} else {
				completeRequest.CompletedType = enumspb.QUERY_RESULT_TYPE_ANSWERED
				completeRequest.QueryResult = blob
			}
			_, err = p.Client.RespondQueryTaskCompleted(testcore.NewContext(), completeRequest)
			return srvPollWorkflowTaskResponse{IsQueryTask: true}, err
		}

		var lastWorkflowTaskScheduleEvent *historypb.HistoryEvent
		for _, e := range events {
			if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED {
				lastWorkflowTaskScheduleEvent = e
			}
		}
		if lastWorkflowTaskScheduleEvent != nil && opts.ExpectedAttemptCount > 1 {
			require.Equal(p.T, opts.ExpectedAttemptCount, int(lastWorkflowTaskScheduleEvent.GetWorkflowTaskScheduledEventAttributes().GetAttempt()))
		}

		commands, err := p.WorkflowTaskHandler(response)
		if err != nil {
			_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
				Failure:   srvNewApplicationFailure(err, false, nil),
				Identity:  p.Identity,
			})
			return srvPollWorkflowTaskResponse{}, err
		}

		request := &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace:                  p.Namespace,
			TaskToken:                  response.TaskToken,
			Identity:                   p.Identity,
			Commands:                   commands,
			ReturnNewWorkflowTask:      true,
			ForceCreateNewWorkflowTask: opts.ForceNewWorkflowTask,
			QueryResults:               srvQueryResults(response.GetQueries(), opts.QueryResult),
		}
		if opts.RespondSticky {
			request.StickyAttributes = &taskqueuepb.StickyExecutionAttributes{
				WorkerTaskQueue:        p.StickyTaskQueue,
				ScheduleToStartTimeout: durationpb.New(p.StickyScheduleToStartTimeout),
			}
		}
		newTask, err := p.Client.RespondWorkflowTaskCompleted(testcore.NewContext(), request)
		return srvPollWorkflowTaskResponse{NewTask: newTask}, err
	}

	return srvPollWorkflowTaskResponse{}, errSrvNoTasks
}

// HandlePartialWorkflowTask handles a workflow task returned in a completion
// response, as the server's testcore.TaskPoller does for sticky tasks.
func (p *srvTaskPoller) HandlePartialWorkflowTask(response *workflowservice.PollWorkflowTaskQueueResponse, forceCreateNewWorkflowTask bool) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	if response == nil || len(response.TaskToken) == 0 {
		return nil, nil
	}

	history := response.History
	if history == nil {
		return nil, errors.New("history is nil")
	}
	events := history.Events
	if len(events) == 0 {
		return nil, errors.New("history events are empty")
	}

	commands, err := p.WorkflowTaskHandler(response)
	if err != nil {
		_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
			Namespace: p.Namespace,
			TaskToken: response.TaskToken,
			Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
			Failure:   srvNewApplicationFailure(err, false, nil),
			Identity:  p.Identity,
		})
		return nil, err
	}

	newTask, err := p.Client.RespondWorkflowTaskCompleted(testcore.NewContext(), &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: p.Namespace,
		TaskToken: response.TaskToken,
		Identity:  p.Identity,
		Commands:  commands,
		StickyAttributes: &taskqueuepb.StickyExecutionAttributes{
			WorkerTaskQueue:        p.StickyTaskQueue,
			ScheduleToStartTimeout: durationpb.New(p.StickyScheduleToStartTimeout),
		},
		ReturnNewWorkflowTask:      true,
		ForceCreateNewWorkflowTask: forceCreateNewWorkflowTask,
	})
	return newTask, err
}

func (p *srvTaskPoller) PollAndProcessActivityTask(dropTask bool) error {
	for attempt := 1; attempt <= 5; attempt++ {
		ctx, cancel := srvPollCtx()
		response, err := p.Client.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
			Namespace: p.Namespace,
			TaskQueue: p.TaskQueue,
			Identity:  p.Identity,
		})
		cancel()
		if err != nil {
			if srvIsPollTimeout(err) {
				continue
			}
			return err
		}
		if response == nil || len(response.TaskToken) == 0 {
			continue
		}
		if dropTask {
			return nil
		}

		result, cancelActivity, err2 := p.ActivityTaskHandler(response)
		if cancelActivity {
			_, err := p.Client.RespondActivityTaskCanceled(testcore.NewContext(), &workflowservice.RespondActivityTaskCanceledRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Details:   payloads.EncodeString("details"),
				Identity:  p.Identity,
			})
			return err
		}
		if err2 != nil {
			_, err := p.Client.RespondActivityTaskFailed(testcore.NewContext(), &workflowservice.RespondActivityTaskFailedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Failure:   srvNewApplicationFailure(err2, false, nil),
				Identity:  p.Identity,
			})
			return err
		}
		_, err = p.Client.RespondActivityTaskCompleted(testcore.NewContext(), &workflowservice.RespondActivityTaskCompletedRequest{
			Namespace: p.Namespace,
			TaskToken: response.TaskToken,
			Identity:  p.Identity,
			Result:    result,
		})
		return err
	}
	return errSrvNoTasks
}

func srvQueryResults(queries map[string]*querypb.WorkflowQuery, queryResult *querypb.WorkflowQueryResult) map[string]*querypb.WorkflowQueryResult {
	result := make(map[string]*querypb.WorkflowQueryResult)
	for k := range queries {
		result[k] = queryResult
	}
	return result
}

func srvNewApplicationFailure(err error, nonRetryable bool, details *commonpb.Payloads) *failurepb.Failure {
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) {
		nonRetryable = applicationErr.NonRetryable()
	}
	return &failurepb.Failure{
		Message: err.Error(),
		Source:  "Functional Tests",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type:         srvErrorType(err),
			NonRetryable: nonRetryable,
			Details:      details,
		}},
	}
}

func srvErrorType(err error) string {
	var typ reflect.Type
	for typ = reflect.TypeOf(err); typ.Kind() == reflect.Pointer; typ = typ.Elem() {
	}
	return typ.Name()
}

// --- compact history assertions (adapted from go.temporal.io/server, MIT) ----

type srvHistoryRequire struct {
	t require.TestingT
}

var (
	srvPublicRgx   = regexp.MustCompile("^[A-Z]")
	srvTypeOfBytes = reflect.TypeOf([]byte(nil))
)

func newSrvHistoryRequire(t require.TestingT) srvHistoryRequire {
	return srvHistoryRequire{t: t}
}

func (h srvHistoryRequire) EqualHistoryEvents(expectedHistory string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistory)
	require.Equalf(h.t, len(expectedHistoryEvents), len(actualHistoryEvents),
		"Length of expected(%d) and actual(%d) histories is not equal - actual history: \n%v",
		len(expectedHistoryEvents), len(actualHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) EqualHistoryEventsSuffix(expectedHistorySuffix string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistorySuffix)
	require.GreaterOrEqualf(h.t, len(actualHistoryEvents), len(expectedHistoryEvents),
		"Length of actual history(%d) must be greater or equal to the length of expected history suffix(%d) - actual history: \n%v",
		len(actualHistoryEvents), len(expectedHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents[len(actualHistoryEvents)-len(expectedHistoryEvents):])
}

func (h srvHistoryRequire) EqualHistoryEventsPrefix(expectedHistoryPrefix string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistoryPrefix)
	require.GreaterOrEqualf(h.t, len(actualHistoryEvents), len(expectedHistoryEvents),
		"Length of actual history(%d) must be greater or equal to the length of expected history prefix(%d) - actual history: \n%v",
		len(actualHistoryEvents), len(expectedHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents[:len(expectedHistoryEvents)])
}

func (h srvHistoryRequire) equalHistoryEvents(
	expectedHistoryEvents []*historypb.HistoryEvent,
	expectedEventsAttributes []map[string]any,
	actualHistoryEvents []*historypb.HistoryEvent,
) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	actualHistoryEvents = h.sanitizeActualHistoryEventsForEquals(expectedHistoryEvents, actualHistoryEvents)
	expectedCompactHistory := h.formatHistoryEvents(expectedHistoryEvents, true)
	actualCompactHistory := h.formatHistoryEvents(actualHistoryEvents, true)
	require.Equal(h.t, expectedCompactHistory, actualCompactHistory)
	h.equalHistoryEventsAttributes(expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) sanitizeActualHistoryEventsForEquals(
	expectedHistoryEvents []*historypb.HistoryEvent,
	actualHistoryEvents []*historypb.HistoryEvent,
) []*historypb.HistoryEvent {
	if len(expectedHistoryEvents) != len(actualHistoryEvents) {
		panic("len(expectedHistoryEvents) != len(actualHistoryEvents)")
	}
	var sanitizedActualHistoryEvents []*historypb.HistoryEvent
	for i, actualHistoryEvent := range actualHistoryEvents {
		sanitizeEventID := expectedHistoryEvents[i].GetEventId() == 0
		sanitizeVersion := expectedHistoryEvents[i].GetVersion() == 0
		if !sanitizeEventID && !sanitizeVersion {
			sanitizedActualHistoryEvents = append(sanitizedActualHistoryEvents, actualHistoryEvent)
			continue
		}
		sanitizedActualHistoryEvent := proto.Clone(actualHistoryEvent).(*historypb.HistoryEvent)
		if sanitizeEventID {
			sanitizedActualHistoryEvent.EventId = 0
		}
		if sanitizeVersion {
			sanitizedActualHistoryEvent.Version = 0
		}
		sanitizedActualHistoryEvents = append(sanitizedActualHistoryEvents, sanitizedActualHistoryEvent)
	}
	return sanitizedActualHistoryEvents
}

func (h srvHistoryRequire) equalHistoryEventsAttributes(
	expectedEventsAttributes []map[string]any,
	actualHistoryEvents []*historypb.HistoryEvent,
) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	for i, expectedEventAttributes := range expectedEventsAttributes {
		if expectedEventAttributes == nil {
			continue
		}
		actualHistoryEvent := actualHistoryEvents[i]
		actualEventAttributes := reflect.ValueOf(actualHistoryEvent.Attributes).Elem().Field(0).Elem()
		h.equalExpectedMapToActualAttributes(expectedEventAttributes, actualEventAttributes, actualHistoryEvent.EventId, "")
	}
}

func (h srvHistoryRequire) formatHistoryEvents(historyEvents []*historypb.HistoryEvent, compact bool) string {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	if len(historyEvents) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, event := range historyEvents {
		var eventIDStr string
		if event.GetEventId() != 0 {
			eventIDStr = fmt.Sprintf("%3d ", event.GetEventId())
		}
		var versionStr string
		if event.GetVersion() != 0 {
			versionStr = fmt.Sprintf("%3s ", "v"+strconv.Itoa(int(event.GetVersion())))
		}
		var eventAttrsJSONStr string
		if !compact {
			eventAttrs := reflect.ValueOf(event.Attributes).Elem().Field(0).Elem().Interface()
			eventAttrsMap := h.structToMap(eventAttrs)
			eventAttrsJSONBytes, err := json.Marshal(eventAttrsMap)
			require.NoError(h.t, err)
			eventAttrsJSONStr = " " + string(eventAttrsJSONBytes)
		}
		_, _ = sb.WriteString(strings.Join([]string{eventIDStr, versionStr, event.GetEventType().String(), eventAttrsJSONStr, "\n"}, ""))
	}
	return sb.String()[:sb.Len()-1]
}

func (h srvHistoryRequire) structToMap(strct any) map[string]any {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	strctV := reflect.ValueOf(strct)
	strctT := strctV.Type()
	ret := map[string]any{}
	for i := 0; i < strctV.NumField(); i++ {
		field := strctV.Field(i)
		if !srvPublicRgx.MatchString(strctT.Field(i).Name) {
			continue
		}
		if field.Kind() == reflect.Pointer && field.IsNil() {
			continue
		}
		fieldName := strctT.Field(i).Name
		ret[fieldName] = h.fieldValue(field)
	}
	return ret
}

func (h srvHistoryRequire) fieldValue(field reflect.Value) any {
	if field.Kind() == reflect.Pointer && field.Elem().Kind() == reflect.Struct {
		return h.structToMap(field.Elem().Interface())
	} else if field.Kind() == reflect.Struct {
		return h.structToMap(field.Interface())
	} else if field.Kind() == reflect.Slice && field.Type() != srvTypeOfBytes {
		fvSlice := make([]any, field.Len())
		for i := 0; i < field.Len(); i++ {
			fvSlice[i] = h.fieldValue(field.Index(i))
		}
		return fvSlice
	} else if field.Kind() == reflect.Map {
		mr := field.MapRange()
		fvMap := make(map[string]any)
		for mr.Next() {
			key := mr.Key().Interface().(string)
			v := mr.Value()
			if v.Kind() == reflect.Pointer && v.IsNil() {
				continue
			}
			fvMap[key] = h.fieldValue(v)
		}
		return fvMap
	}
	fieldValue := field.Interface()
	if fieldValueBytes, ok := fieldValue.([]byte); ok {
		fieldValue = string(fieldValueBytes)
	}
	return fieldValue
}

func (h srvHistoryRequire) equalExpectedMapToActualAttributes(expectedMap map[string]any, actualAttributesV reflect.Value, eventID int64, attrPrefix string) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	if actualAttributesV.Kind() == reflect.Pointer {
		actualAttributesV = actualAttributesV.Elem()
	}
	for attrName, expectedValue := range expectedMap {
		var actualV reflect.Value
		if actualAttributesV.Kind() == reflect.Map {
			actualV = actualAttributesV.MapIndex(reflect.ValueOf(attrName))
		} else if actualAttributesV.Kind() == reflect.Struct {
			actualV = actualAttributesV.FieldByName(attrName)
		} else {
			if attrPrefix == "" {
				attrPrefix = "."
			}
			require.Failf(h.t, "", "Value of property %s for EventID=%v expected to be struct or map but was of type %s", attrPrefix, eventID, actualAttributesV.Type().String())
		}
		if actualV.Kind() == reflect.Invalid {
			require.Failf(h.t, "", "Expected property %s.%s wasn't found for EventID=%v", attrPrefix, attrName, eventID)
		}
		if expectedValue == nil {
			if !actualV.IsNil() {
				require.Failf(h.t, "", "Value of property %s.%s for EventID=%v expected to be nil", attrPrefix, attrName, eventID)
			}
			continue
		}
		if es, ok := expectedValue.([]any); ok {
			for i, ei := range es {
				eim := ei.(map[string]any)
				h.equalExpectedMapToActualAttributes(eim, actualV.Index(i), eventID, attrPrefix+"."+attrName+"["+strconv.Itoa(i)+"]")
			}
			continue
		}
		if em, ok := expectedValue.(map[string]any); ok {
			if actualV.IsNil() {
				require.Failf(h.t, "", "Value of property %s.%s for EventID=%v expected to be struct or map but was nil", attrPrefix, attrName, eventID)
			}
			h.equalExpectedMapToActualAttributes(em, actualV, eventID, attrPrefix+"."+attrName)
			continue
		}
		actualValue := actualV.Interface()
		if actualValueBytes, ok := actualValue.([]byte); ok {
			actualValue = string(actualValueBytes)
		}
		require.EqualValues(h.t, expectedValue, actualValue, "Values of %s.%s property are not equal for EventID=%v", attrPrefix, attrName, eventID)
	}
}

func (h srvHistoryRequire) parseHistory(history string) ([]*historypb.HistoryEvent, []map[string]any) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	var historyEvents []*historypb.HistoryEvent
	var eventsAttrs []map[string]any
	prevEventID := 0
	firstEvent := true
	for lineNum, eventLine := range strings.Split(history, "\n") {
		fields := strings.Fields(eventLine)
		if len(fields) == 0 || fields[0] == "//" {
			continue
		}
		nextFieldIndex := 0
		eventID, err := strconv.Atoi(fields[nextFieldIndex])
		if err == nil {
			nextFieldIndex++
		}
		if !firstEvent && eventID != 0 && eventID != prevEventID+1 {
			require.FailNowf(h.t, "", "Wrong EventID sequence after EventID %d on line %d", prevEventID, lineNum+1)
		}
		prevEventID = eventID
		firstEvent = false
		var eventVersion int
		if fields[nextFieldIndex][0:1] == "v" {
			eventVersion, err = strconv.Atoi(fields[nextFieldIndex][1:])
			if err != nil {
				require.FailNowf(h.t, "", "Wrong event version %s on line %d. Must be in v1 format", fields[nextFieldIndex], lineNum+1)
			}
			nextFieldIndex++
		}
		eventType, err := enumspb.EventTypeFromString(fields[nextFieldIndex])
		if err != nil {
			require.FailNowf(h.t, "", "Unknown event type %s for event on line %d", fields[nextFieldIndex], lineNum+1)
		}
		historyEvents = append(historyEvents, &historypb.HistoryEvent{
			EventId:   int64(eventID),
			Version:   int64(eventVersion),
			EventType: eventType,
		})
		nextFieldIndex++
		var jb strings.Builder
		for i := nextFieldIndex; i < len(fields); i++ {
			if strings.HasPrefix(fields[i], "//") {
				break
			}
			_, _ = jb.WriteString(fields[i])
			_, _ = jb.WriteRune(' ')
		}
		var eventAttrs map[string]any
		if jb.Len() > 0 {
			err = json.Unmarshal([]byte(jb.String()), &eventAttrs)
			if err != nil {
				require.FailNowf(h.t, err.Error(), "Failed to unmarshal attributes %q for event on line %d", jb.String(), lineNum+1)
			}
		}
		eventsAttrs = append(eventsAttrs, eventAttrs)
	}
	return historyEvents, eventsAttrs
}

// srvTimeValue is go.temporal.io/server/common/primitives/timestamp.TimeValue.
func srvTimeValue(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

// serialization shims the one use of
// go.temporal.io/server/common/persistence/serialization in the ported tests.
type srvSerializationShim struct{}

func (srvSerializationShim) NewSerializer() srvSerializer { return srvSerializer{} }

type srvSerializer struct{}

func (srvSerializer) DeserializeEvents(*commonpb.DataBlob) ([]*historypb.HistoryEvent, error) {
	return nil, nil
}

var serialization = srvSerializationShim{}
