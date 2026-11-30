// Package temporalcompat serves Temporal's WorkflowService in process, on
// top of romancy.
//
// The official Temporal Go SDK connects to it over an in-memory gRPC
// connection (bufconn); nothing in the SDK is changed. One Temporal workflow
// execution is one romancy instance, run by a romancy workflow (driver.go)
// that keeps the execution's history in Temporal's own event format. A
// round is one workflow task: its inputs (signals, activity results, timers
// that fired, cancel requests), the task's scheduled/started/completed
// events and the events of the commands the worker returned. The round is
// recorded after the worker completed the task and before any command is
// carried out.
//
// The SDK does everything on the workflow side: the coroutine dispatcher,
// matching commands against the history (nondeterminism), GetVersion
// markers, SDK flags, the sticky cache. The frontend does what a Temporal
// server does for one execution: it turns commands into events, runs the
// activity attempts (retry policy, timeouts, heartbeats) and hands tasks to
// the worker of its own process.
package temporalcompat

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgryski/go-farm"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy"
)

const (
	Namespace = "default"
	Inbox     = "temporal_inbox"

	// pollWait is how long a history long poll waits, a Temporal server's
	// history.longPollExpirationInterval.
	pollWait = 20 * time.Second
	// taskPollWait is how long a task queue poll waits, a Temporal
	// server's matching.longPollExpirationInterval.
	taskPollWait               = time.Minute
	defaultWorkflowTaskTimeout = 10 * time.Second
	stickyScheduleToStart      = 5 * time.Second
	// speculativeScheduleToStart is a Temporal server's
	// SpeculativeWorkflowTaskScheduleToStartTimeout.
	speculativeScheduleToStart = 5 * time.Second
	// stickyPollerWindow is how long after its last poll a sticky worker
	// counts as there (matching's stickyPollerUnavailableWindow).
	stickyPollerWindow = 10 * time.Second
)

// WorkflowName is the romancy workflow name of the executions of a task
// queue: a process runs the executions of the queues it serves.
func WorkflowName(taskQueue string) string { return "temporal/" + taskQueue }

// Options configures a Frontend.
type Options struct {
	// Namespace is the one namespace this frontend serves ("default").
	Namespace string
	// TaskQueues are the queues whose executions this process runs. A
	// process that only starts or signals workflows leaves it empty.
	TaskQueues []string
	Logger     *slog.Logger
	// PollInterval is how often in-process waits look at the inbox and the
	// instance status (200ms).
	PollInterval time.Duration
	// NoSticky sends every workflow task with the full history.
	NoSticky bool
	// SearchAttributes are the registered custom search attributes, with
	// their types (default: DevServerSearchAttributes). A query may also
	// name an attribute that some run has, whatever its registration.
	SearchAttributes map[string]enumspb.IndexedValueType
	// WaitInProcess is how close a timer (or another deadline) must be for
	// a waiting run to wait for it in the process instead of suspending
	// (10s). A suspended run comes back half this long before its next
	// deadline. Keep it above romancy's message check interval (5s).
	WaitInProcess time.Duration
	// HistorySizeSuggestContinueAsNew and HistoryCountSuggestContinueAsNew
	// are the history size in bytes (4 MiB) and length in events (4096)
	// from which workflow tasks suggest continue-as-new: a Temporal server's
	// limit.historySize.suggestContinueAsNew and
	// limit.historyCount.suggestContinueAsNew.
	HistorySizeSuggestContinueAsNew  int64
	HistoryCountSuggestContinueAsNew int64
	// MaxInFlightUpdates and MaxTotalUpdates are the most updates a run
	// takes in flight (10) and in all (2000), MaxInFlightUpdatePayloads
	// the most bytes its updates in flight take (20 MiB), and
	// MaxTotalUpdatesSuggestContinueAsNew the share of MaxTotalUpdates
	// (0.9) from which its workflow tasks suggest continue-as-new: a
	// Temporal server's history.maxInFlightUpdates,
	// history.maxTotalUpdates, history.maxInFlightUpdatePayloads and
	// history.maxTotalUpdates.suggestContinueAsNewThreshold. A negative
	// value turns the limit or the suggestion off.
	MaxInFlightUpdates                  int
	MaxTotalUpdates                     int
	MaxInFlightUpdatePayloads           int
	MaxTotalUpdatesSuggestContinueAsNew float64
	// EnableEagerWorkflowStart is a Temporal server's
	// system.enableEagerWorkflowStart, off by default as there: a start
	// that asks for eager execution (RequestEagerExecution), with no start
	// delay or cron schedule, gets its run's first workflow task in the
	// response, started by the starter. GetSystemInfo reports the
	// capability either way, as a Temporal server does; DescribeNamespace
	// reports this option.
	EnableEagerWorkflowStart bool
	// BlobSizeLimitError and BlobSizeLimitWarn are the per-event blob size
	// limits in bytes (2 MiB and 512 KiB): a Temporal server's
	// limit.blobSize.error and limit.blobSize.warn.
	BlobSizeLimitError int
	BlobSizeLimitWarn  int
	// MemoSizeLimitError and MemoSizeLimitWarn are the per-workflow memo
	// size limits in bytes (2 MiB and 2 KiB): a Temporal server's
	// limit.memoSize.error and limit.memoSize.warn.
	MemoSizeLimitError int
	MemoSizeLimitWarn  int
	// MutableStateActivityFailureSizeLimitError and
	// MutableStateActivityFailureSizeLimitWarn are the size limits in bytes
	// (4 KiB and 2 KiB) of the failure a retried activity attempt leaves as
	// the activity's last failure: a Temporal server's
	// limit.mutableStateActivityFailureSize.error and .warn. A larger one
	// becomes a server failure whose cause is the failure truncated to the
	// error limit.
	MutableStateActivityFailureSizeLimitError int
	MutableStateActivityFailureSizeLimitWarn  int
	// The per-workflow limits of pending work (2000 each, none when
	// negative): a Temporal server's limit.numPendingActivities.error,
	// limit.numPendingChildExecutions.error, limit.numPendingSignals.error
	// and limit.numPendingCancelRequests.error. A workflow task that would
	// schedule one more activity, start one more child, or send one more
	// signal or cancel request than its limit fails.
	NumPendingActivitiesLimit      int
	NumPendingChildExecutionsLimit int
	NumPendingSignalsLimit         int
	NumPendingCancelRequestsLimit  int
	// MaximumSignalsPerExecution is the number of signals a run takes
	// (10000, none when negative): a Temporal server's
	// history.maximumSignalsPerExecution. A signal past it is
	// InvalidArgument, and a workflow's signal command fails with
	// SIGNAL_COUNT_LIMIT_EXCEEDED.
	MaximumSignalsPerExecution int
	// WorkflowTaskHeartbeatTimeout is how long a run may only heartbeat its
	// workflow task, completing it with ForceCreateNewWorkflowTask and no
	// commands or messages, from the scheduled time of the task the
	// heartbeats began with (30 minutes): a Temporal server's
	// history.workflowTaskHeartbeatTimeout. The heartbeat after it times the
	// task out instead, and the worker hears NotFound.
	WorkflowTaskHeartbeatTimeout time.Duration
	// WorkflowIDReuseMinimalInterval is how soon a workflow ID may have its
	// next run (1 second, none when negative): a Temporal server's
	// history.workflowIdReuseMinimalInterval. The run that continues a run
	// as new, as its retry or as its cron schedule's next waits before its
	// first task until the interval has passed since the run's execution
	// time. With EnableWorkflowIDReuseStartTimeValidation, a start that
	// would terminate a run started no longer ago fails with
	// ResourceExhausted (BUSY_WORKFLOW).
	WorkflowIDReuseMinimalInterval time.Duration
	// EnableWorkflowIDReuseStartTimeValidation is a Temporal server's
	// history.enableWorkflowIdReuseStartTimeValidation, off by default as
	// there: a start may then terminate a run however recently it started.
	EnableWorkflowIDReuseStartTimeValidation bool
	// EnableRequestIdRefLinks makes the link of a start that a run took
	// with OnConflictOptions.AttachRequestId a reference to its request ID
	// (RequestIdRef, to the run's WorkflowExecutionOptionsUpdated event):
	// a Temporal server's history.enableRequestIdRefLinks. Off, the link is
	// to the run's started event.
	EnableRequestIdRefLinks bool
	// MaximumBufferedEventsBatch and MaximumBufferedEventsSizeInBytes bound
	// what may wait for the next workflow task while a worker has the
	// current one: 100 events, and 2 MiB of them (a Temporal server's
	// history.maximumBufferedEventsBatch and
	// history.maximumBufferedEventsSizeInBytes). Past either, the task fails
	// with FORCE_CLOSE_COMMAND, what waited is written at once, and the
	// next task is scheduled. Zero is the default; a negative value has no
	// bound.
	MaximumBufferedEventsBatch       int
	MaximumBufferedEventsSizeInBytes int
	// HistorySizeLimitError and HistoryCountLimitError are the history
	// size in bytes (50 MiB) and length in events (51200) past which the
	// next change to a run terminates it instead (identity
	// "history-service", after a workflow task a worker has fails with
	// FORCE_CLOSE_COMMAND), and the request that brought the change fails
	// with InvalidArgument: a Temporal server's limit.historySize.error and
	// limit.historyCount.error. HistorySizeLimitWarn and
	// HistoryCountLimitWarn (10 MiB, 10240) are where it starts to warn in
	// the log (limit.historySize.warn, limit.historyCount.warn).
	HistorySizeLimitError  int64
	HistorySizeLimitWarn   int64
	HistoryCountLimitError int64
	HistoryCountLimitWarn  int64
	// ShowInternalErrorDetails returns Unknown and Internal errors as they
	// are. A Temporal server's frontend.maskInternalErrorDetails is on by
	// default: such an error of a request that names a namespace reaches
	// the client as "something went wrong, please retry (<hash>)", and the
	// frontend logs the original with the same hash.
	ShowInternalErrorDetails bool
}

// Frontend is the in-process WorkflowService.
type Frontend struct {
	app  *romancy.App
	opts Options
	log  *slog.Logger
	lis  *bufconn.Listener
	srv  *grpc.Server

	mu  sync.Mutex
	wtq map[string]*queue[*wtItem]
	atq map[string]*queue[*atItem]
	wts map[string]*wtItem // workflow tasks waiting for a response, by token
	ats map[string]*atItem // activity tasks waiting for a response, by token
	// pendingActs: the activities of the runs this process drives that
	// have not closed, from when they start to when their attempts end
	// (awaitATByID).
	pendingActs map[actKey]*actState
	sticky      map[string]stickyInfo  // by run ID
	inflight    map[string]*wtItem     // the workflow task in flight, by run ID
	eager       map[string]*eagerClaim // the starts that wait for their run's first task (eagerClaim), by run ID
	runs        map[string]*localRun   // runs this process is running, by run ID
	upd         updNotifier            // update RPCs waiting for a stage
	hist        broadcast              // history long polls waiting for a change
	pollers     pollerTracker          // pollers this process has seen
	// unservedPolls are the task queues not in Options.TaskQueues whose
	// workflow tasks a worker polled here, reported once (warnUnserved).
	unservedPolls sync.Map
	// queries are the runs' query registries (query.go): the queries that
	// wait for a workflow task, by run ID, then query ID.
	queries map[string]map[string]*bufferedQuery
	// schedTimers wake the schedule instances whose last step ran here, by
	// instance ID (schedules.go).
	schedTimers map[string]*time.Timer
	stopped     bool
	// When a schedule's instance recurs (schedules.go); tests lower them.
	schedRecurAfter, schedRecurMax atomic.Int32
	// schedSkew shifts the clock of schedule steps and changes (tests).
	schedSkew atomic.Int64
	// reuseInterval is Options.WorkflowIDReuseMinimalInterval, none when
	// not positive; tests change it, as a Temporal server's dynamic config.
	reuseInterval atomic.Int64
	// maxInFlightUpdates, maxTotalUpdates, maxUpdatePayloads and
	// suggestUpdatesShare (the bits of a float64) are the update options
	// (updateLimits); tests change them.
	maxInFlightUpdates  atomic.Int64
	maxTotalUpdates     atomic.Int64
	maxUpdatePayloads   atomic.Int64
	suggestUpdatesShare atomic.Uint64
	// suggestSize is Options.HistorySizeSuggestContinueAsNew; tests change
	// it.
	suggestSize atomic.Int64
	// requestIDRefLinks is Options.EnableRequestIdRefLinks; tests change
	// it.
	requestIDRefLinks atomic.Bool
	// viewCalls counts the run reads through view; tests read it.
	viewCalls atomic.Int64

	// The romancy activities of a run's kernel steps (driver.go, children.go).
	roundAct       *romancy.Activity[roundInput, Round]
	transferAct    *romancy.Activity[transferIn, transferOut]
	parentCloseAct *romancy.Activity[parentCloseIn, struct{}]
	updAbortAct    *romancy.Activity[updAbortIn, struct{}]
	// The step of a schedule's instance (schedules.go).
	schedStepAct *romancy.Activity[schedStepIn, schedStepOut]
	// The step of a batch job's instance (batch.go). Unlike the other
	// kernel activities it is not transactional: every operation it applies
	// has its own transaction through the operation's RPC handler.
	batchStepAct *romancy.Activity[batchStepIn, batchStepOut]

	beforeCloseRound func(wfID string)  // tests: runs before a closing round is recorded
	beforeWake       func(runID string) // tests: runs when a run is woken for an inbox message
	// tests: runs once an activity attempt ended, before it is recorded
	beforeAttemptRecorded func(activityID string, attempt int32)
}

type stickyInfo struct {
	queue       string
	lastStarted int64 // started event ID of the last task the worker completed
}

// pollerKey is the task queue and task type a poller polled.
type pollerKey struct {
	queue    string
	taskType enumspb.TaskQueueType
}

type pollerEntry struct {
	identity string
	at       time.Time
}

// pollerTracker records the pollers this process has seen, by queue, task
// type and identity. A later poll replaces the poller's previous time.
type pollerTracker struct {
	mu   sync.Mutex
	seen map[pollerKey]map[string]time.Time
}

func (p *pollerTracker) record(queue string, taskType enumspb.TaskQueueType, identity string, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = map[pollerKey]map[string]time.Time{}
	}
	key := pollerKey{queue: queue, taskType: taskType}
	if p.seen[key] == nil {
		p.seen[key] = map[string]time.Time{}
	}
	p.seen[key][identity] = at
}

// list is the pollers seen since the given time, newest first.
func (p *pollerTracker) list(queue string, taskType enumspb.TaskQueueType, since time.Time) []pollerEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []pollerEntry
	for identity, at := range p.seen[pollerKey{queue: queue, taskType: taskType}] {
		if !at.Before(since) {
			out = append(out, pollerEntry{identity: identity, at: at})
		}
	}
	slices.SortFunc(out, func(a, b pollerEntry) int { return b.at.Compare(a.at) })
	return out
}

// New creates the frontend and registers the romancy workflows of its task
// queues; call it before app.Start.
func New(app *romancy.App, opts Options) *Frontend {
	if opts.PollInterval == 0 {
		opts.PollInterval = 200 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Namespace == "" {
		opts.Namespace = Namespace
	}
	if opts.SearchAttributes == nil {
		opts.SearchAttributes = DevServerSearchAttributes
	}
	if opts.WaitInProcess == 0 {
		opts.WaitInProcess = 10 * time.Second
	}
	if opts.HistorySizeSuggestContinueAsNew == 0 {
		opts.HistorySizeSuggestContinueAsNew = 4 * 1024 * 1024
	}
	if opts.HistoryCountSuggestContinueAsNew == 0 {
		opts.HistoryCountSuggestContinueAsNew = 4 * 1024
	}
	if opts.BlobSizeLimitError == 0 {
		opts.BlobSizeLimitError = 2 * 1024 * 1024
	}
	if opts.BlobSizeLimitWarn == 0 {
		opts.BlobSizeLimitWarn = 512 * 1024
	}
	if opts.MemoSizeLimitError == 0 {
		opts.MemoSizeLimitError = 2 * 1024 * 1024
	}
	if opts.MemoSizeLimitWarn == 0 {
		opts.MemoSizeLimitWarn = 2 * 1024
	}
	if opts.MutableStateActivityFailureSizeLimitError == 0 {
		opts.MutableStateActivityFailureSizeLimitError = 4 * 1024
	}
	if opts.MutableStateActivityFailureSizeLimitWarn == 0 {
		opts.MutableStateActivityFailureSizeLimitWarn = 2 * 1024
	}
	if opts.MaximumSignalsPerExecution == 0 {
		opts.MaximumSignalsPerExecution = 10000
	}
	if opts.WorkflowTaskHeartbeatTimeout == 0 {
		opts.WorkflowTaskHeartbeatTimeout = 30 * time.Minute
	}
	if opts.WorkflowIDReuseMinimalInterval == 0 {
		opts.WorkflowIDReuseMinimalInterval = time.Second
	}
	if opts.MaximumBufferedEventsBatch == 0 {
		opts.MaximumBufferedEventsBatch = 100
	}
	if opts.MaximumBufferedEventsSizeInBytes == 0 {
		opts.MaximumBufferedEventsSizeInBytes = 2 * 1024 * 1024
	}
	if opts.HistorySizeLimitError == 0 {
		opts.HistorySizeLimitError = 50 * 1024 * 1024
	}
	if opts.HistorySizeLimitWarn == 0 {
		opts.HistorySizeLimitWarn = 10 * 1024 * 1024
	}
	if opts.HistoryCountLimitError == 0 {
		opts.HistoryCountLimitError = 50 * 1024
	}
	if opts.HistoryCountLimitWarn == 0 {
		opts.HistoryCountLimitWarn = 10 * 1024
	}
	for _, limit := range []*int{&opts.NumPendingActivitiesLimit, &opts.NumPendingChildExecutionsLimit,
		&opts.NumPendingSignalsLimit, &opts.NumPendingCancelRequestsLimit} {
		if *limit == 0 {
			*limit = 2000
		}
	}
	f := &Frontend{
		app: app, opts: opts, log: opts.Logger,
		wtq: map[string]*queue[*wtItem]{}, atq: map[string]*queue[*atItem]{},
		wts: map[string]*wtItem{}, ats: map[string]*atItem{}, pendingActs: map[actKey]*actState{},
		sticky: map[string]stickyInfo{}, inflight: map[string]*wtItem{}, eager: map[string]*eagerClaim{}, runs: map[string]*localRun{},
		queries: map[string]map[string]*bufferedQuery{}, schedTimers: map[string]*time.Timer{},
	}
	f.reuseInterval.Store(int64(opts.WorkflowIDReuseMinimalInterval))
	f.requestIDRefLinks.Store(opts.EnableRequestIdRefLinks)
	f.maxInFlightUpdates.Store(int64(cmp.Or(opts.MaxInFlightUpdates, 10)))
	f.maxTotalUpdates.Store(int64(cmp.Or(opts.MaxTotalUpdates, 2000)))
	f.maxUpdatePayloads.Store(int64(cmp.Or(opts.MaxInFlightUpdatePayloads, 20*1024*1024)))
	f.suggestUpdatesShare.Store(math.Float64bits(cmp.Or(opts.MaxTotalUpdatesSuggestContinueAsNew, 0.9)))
	f.suggestSize.Store(opts.HistorySizeSuggestContinueAsNew)
	f.schedRecurAfter.Store(scheduleRecurAfter)
	f.schedRecurMax.Store(scheduleRecurMax)
	f.roundAct = romancy.DefineActivity("temporal_round", f.recordRound, romancy.WithRetryPolicy[roundInput, Round](kernelRetry))
	f.transferAct = romancy.DefineActivity("temporal_transfer", f.transfer, romancy.WithRetryPolicy[transferIn, transferOut](kernelRetry))
	f.parentCloseAct = romancy.DefineActivity("temporal_parent_close", f.parentClose,
		romancy.WithRetryPolicy[parentCloseIn, struct{}](kernelRetry),
		romancy.WithTransactional[parentCloseIn, struct{}](false)) // its own transaction, with the child held still
	f.updAbortAct = romancy.DefineActivity("temporal_update_abort", f.abortUpdates,
		romancy.WithRetryPolicy[updAbortIn, struct{}](kernelRetry))
	f.schedStepAct = romancy.DefineActivity("temporal_schedule_step", f.scheduleStep,
		romancy.WithRetryPolicy[schedStepIn, schedStepOut](kernelRetry),
		romancy.WithTransactional[schedStepIn, schedStepOut](false)) // its own transaction, with a run it terminates held still
	f.batchStepAct = romancy.DefineActivity("temporal_batch_step", f.batchStep,
		romancy.WithRetryPolicy[batchStepIn, batchStepOut](kernelRetry),
		romancy.WithTransactional[batchStepIn, batchStepOut](false))
	for _, q := range opts.TaskQueues {
		romancy.RegisterWorkflow(app, romancy.DefineWorkflow(WorkflowName(q), f.run))
	}
	// Every process runs schedules and batch jobs, whatever its task queues.
	romancy.RegisterWorkflow(app, romancy.DefineWorkflow(scheduleWorkflowName, f.runSchedule))
	romancy.RegisterWorkflow(app, romancy.DefineWorkflow(batchWorkflowName, f.runBatch))
	return f
}

// maxRequestBytes is the largest request the frontend takes, gRPC's
// default as on a Temporal server: it bounds what an input not yet in a
// run's history can add to it (needsSettling).
const maxRequestBytes = 4 << 20

// Start serves the WorkflowService and the OperatorService on the in-memory
// listener.
func (f *Frontend) Start() {
	f.lis = bufconn.Listen(8 << 20)
	// Handlers return serviceerror values; the SDK reads their gRPC status
	// (NotFound, AlreadyStarted, ...), as a Temporal server sends it.
	f.srv = grpc.NewServer(grpc.MaxRecvMsgSize(maxRequestBytes), grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		resp, err := h(ctx, req)
		if err != nil {
			return nil, f.maskError(req, info.FullMethod, err)
		}
		return resp, nil
	}))
	workflowservice.RegisterWorkflowServiceServer(f.srv, &service{f: f})
	operatorservice.RegisterOperatorServiceServer(f.srv, &operatorService{f: f})
	healthcheck := health.NewServer()
	healthcheck.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthcheck.SetServingStatus("temporal.api.workflowservice.v1.WorkflowService", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(f.srv, healthcheck)
	go func() { _ = f.srv.Serve(f.lis) }()
}

// errorFrontendMasked is the server's errorFrontendMasked.
const errorFrontendMasked = "something went wrong, please retry"

// maskError is a handler's error as the client hears it: its gRPC status,
// and for an Unknown or Internal error of a request that names a namespace
// the server's MaskInternalErrorDetailsInterceptor: a neutral message with
// the hash of the original (common.ErrorHash of the message the frontend
// got), which is logged.
func (f *Frontend) maskError(req any, method string, err error) error {
	st := serviceerror.ToStatus(err)
	if f.opts.ShowInternalErrorDetails || (st.Code() != codes.Unknown && st.Code() != codes.Internal) {
		return st.Err()
	}
	named, ok := req.(interface{ GetNamespace() string })
	if !ok || named.GetNamespace() == "" {
		return st.Err()
	}
	hash := fmt.Sprintf("%08x", farm.Fingerprint32([]byte(st.Message())))
	f.log.Error("masked service failures", "operation", method, "namespace", named.GetNamespace(),
		"hash", hash, "grpc_code", st.Code().String(), "error", st.Message())
	return status.New(st.Code(), fmt.Sprintf("%s (%s)", errorFrontendMasked, hash)).Err()
}

// Serve serves the frontend's gRPC services on lis (for example a TCP
// listener) until Stop; call it after Start. It may be called for several
// listeners. It returns grpc.Server.Serve's error.
func (f *Frontend) Serve(lis net.Listener) error {
	return f.srv.Serve(lis)
}

// Stop stops serving; pending long polls end.
func (f *Frontend) Stop() {
	f.mu.Lock()
	f.stopped = true
	for id, t := range f.schedTimers {
		t.Stop()
		delete(f.schedTimers, id)
	}
	f.mu.Unlock()
	if f.srv != nil {
		f.srv.Stop()
	}
}

// ClientOptions points Temporal client options at this frontend. Pass the
// result to the SDK's client.Dial; worker.New then takes that client as is.
func (f *Frontend) ClientOptions(o client.Options) client.Options {
	o.HostPort = "passthrough:///romancy"
	if o.Namespace == "" {
		o.Namespace = f.opts.Namespace
	}
	o.ConnectionOptions.DialOptions = append(o.ConnectionOptions.DialOptions,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return f.lis.DialContext(ctx) }))
	return o
}

// --- task queues -------------------------------------------------------------

// queue is a task queue: pollers long-poll it, the driver pushes tasks and
// may take back one nobody picked up yet.
type queue[T comparable] struct {
	mu      sync.Mutex
	items   []T
	wake    chan struct{}
	waiting int // polls waiting for a task
}

func newQueue[T comparable]() *queue[T] { return &queue[T]{wake: make(chan struct{})} }

func (q *queue[T]) push(it T) {
	q.mu.Lock()
	q.items = append(q.items, it)
	close(q.wake)
	q.wake = make(chan struct{})
	q.mu.Unlock()
}

func (q *queue[T]) pop(ctx context.Context, wait time.Duration) (T, bool) {
	t := time.NewTimer(wait)
	defer t.Stop()
	q.mu.Lock()
	q.waiting++
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.waiting--
		q.mu.Unlock()
	}()
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			return it, true
		}
		wake := q.wake
		q.mu.Unlock()
		var zero T
		select {
		case <-wake:
		case <-ctx.Done():
			return zero, false
		case <-t.C:
			return zero, false
		}
	}
}

// polled reports whether a poll waits on the queue now.
func (q *queue[T]) polled() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting > 0
}

// remove takes back a task that is still queued.
func (q *queue[T]) remove(it T) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i := slices.Index(q.items, it); i >= 0 {
		q.items = slices.Delete(q.items, i, i+1)
		return true
	}
	return false
}

func (f *Frontend) wtQueue(name string) *queue[*wtItem] {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.wtq[name]
	if !ok {
		q = newQueue[*wtItem]()
		f.wtq[name] = q
	}
	return q
}

func (f *Frontend) atQueue(name string) *queue[*atItem] {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.atq[name]
	if !ok {
		q = newQueue[*atItem]()
		f.atq[name] = q
	}
	return q
}

// --- tasks ---------------------------------------------------------------------

type wtItem struct {
	token   string
	runID   string
	resp    *workflowservice.PollWorkflowTaskQueueResponse
	started *historypb.HistoryEvent   // WorkflowTaskStarted: identity and time are set when polled
	full    []*historypb.HistoryEvent // the whole history of the task
	// baseLen and baseBytes are the length and size of the recorded
	// history that full begins with; the task's own events follow.
	baseLen   int
	baseBytes int64
	// origScheduled is the server's OriginalScheduledTime: that of the
	// task a heartbeat task continues, else the task's own.
	origScheduled *timestamppb.Timestamp
	polledFrom    string // the task queue the worker polled (takeWT, under f.mu)
	// takeReq is the handshake through which the run's driver hands the
	// task to the worker that polled it (nil for a query task).
	takeReq chan takeRequest
	// speculative: the task's scheduled and started events are not in the
	// history (under f.mu). A Temporal server keeps a speculative task in
	// mutable state only until another event comes.
	speculative bool
	taken       chan struct{}
	once        sync.Once
	result      chan wtResult // unbuffered: a send succeeds only while the driver waits
	gone        chan struct{} // closed when the driver stops waiting
}

// wtResult is the worker's response. The driver answers ack once the
// response is recorded: as on a Temporal server, a response that returned
// OK is durable.
type wtResult struct {
	completed *workflowservice.RespondWorkflowTaskCompletedRequest
	reply     *workflowservice.RespondWorkflowTaskCompletedResponse // the driver fills it in before ack
	failed    *workflowservice.RespondWorkflowTaskFailedRequest
	query     *workflowservice.RespondQueryTaskCompletedRequest
	timedOut  bool
	// schedTimedOut: no worker started the task in its schedule-to-start
	// timeout.
	schedTimedOut bool
	// forceClosed: more waits for the next task than a Temporal server
	// buffers (bufferFull).
	forceClosed bool
	ack         chan error
}

// takeRequest asks the driver of a workflow task's run for the task on
// behalf of the worker that polled it; done closes once it has it.
type takeRequest struct {
	identity string
	tq       *taskqueuepb.TaskQueue       // the queue polled, of kind NORMAL when the poll named none
	stamp    *commonpb.WorkerVersionStamp // the started event's worker version
	// suggest is the started event's continue-as-new suggestion, which the
	// driver works out as it hands the task over (takeTask).
	suggest bool
	done    chan struct{}
}

// handOver gives a workflow task that a poll took off its queue to the
// worker. The run's driver takes it (driver.go, takeTask) after it adds
// the inputs that came while the task waited, which a Temporal server
// writes before the task's started event. A task whose run stopped waiting
// for it is gone (false).
func (f *Frontend) handOver(ctx context.Context, it *wtItem, identity string, tq *taskqueuepb.TaskQueue, stamp *commonpb.WorkerVersionStamp) bool {
	if it.takeReq == nil { // a query task
		f.takeWT(it, identity, tq.GetName())
		return true
	}
	done := make(chan struct{})
	select {
	case it.takeReq <- takeRequest{identity: identity, tq: tq, stamp: stamp, done: done}:
	case <-it.gone:
		return false
	case <-ctx.Done():
		f.wtQueue(tq.GetName()).push(it) // the next poll takes it
		return false
	}
	select {
	case <-done:
		return true
	case <-it.gone:
		return false
	}
}

// takeWT marks the task taken by a worker.
func (f *Frontend) takeWT(it *wtItem, identity, queue string) {
	f.takeAt(it, takeRequest{identity: identity, tq: &taskqueuepb.TaskQueue{Name: queue}}, timestamppb.New(time.Now().UTC()))
}

// takeAt marks the task taken by a worker at now. It holds f.mu, under
// which inflightHistory copies the started event it writes.
func (f *Frontend) takeAt(it *wtItem, tr takeRequest, now *timestamppb.Timestamp) {
	defer f.hist.notify() // the started event is in the history now
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeLocked(it, tr, now)
}

// takeLocked is takeAt for a caller that holds f.mu. As on a Temporal
// server (AddWorkflowTaskStartedEvent), the started event takes the
// worker's identity and stamp, the time and the continue-as-new
// suggestion when the task starts. As on a Temporal server
// (CreateRecordWorkflowTaskStartedResponseWithRawHistory), a workflow task
// carries the queries its run's registry holds when it starts.
func (f *Frontend) takeLocked(it *wtItem, tr takeRequest, now *timestamppb.Timestamp) {
	it.once.Do(func() {
		it.polledFrom = tr.tq.GetName()
		if it.started != nil { // a query task has no events
			a := it.started.GetWorkflowTaskStartedEventAttributes()
			a.Identity, a.WorkerVersion = tr.identity, tr.stamp //nolint:staticcheck // as the server
			a.SuggestContinueAsNew = tr.suggest
			it.started.EventTime = now
			if it.resp.GetAttempt() <= 1 && !it.speculative && it.started.TaskId == 0 {
				it.started.TaskId = nextTaskID() // written now, unlike a transient or speculative task's
			}
			it.resp.Queries = f.bufferedQueriesLocked(it.runID)
		}
		it.resp.StartedTime = now
		close(it.taken)
	})
}

// queueTaken is the task queue a worker polled the task from: empty while
// no worker has it.
func (f *Frontend) queueTaken(it *wtItem) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return it.polledFrom
}

type atItem struct {
	token    string
	resp     *workflowservice.PollActivityTaskQueueResponse
	q        *queue[*atItem] // where it waits until a worker or a completion by ID takes it
	taken    chan struct{}
	once     sync.Once
	result   chan atResult // unbuffered, as wtItem.result
	gone     chan struct{} // closed when the attempt stops waiting (end)
	goneOnce sync.Once

	mu        sync.Mutex
	identity  string
	startedAt time.Time
	lastBeat  time.Time // the start, then the last heartbeat
	beatAt    time.Time // the last heartbeat; zero before the first
	details   *commonpb.Payloads
	// beatBy is the identity of the last heartbeat that named one: a
	// Temporal server's RetryLastWorkerIdentity, which Describe shows.
	beatBy     string
	cancelReq  bool
	fabricated bool // taken for a completion by ID (takeOnBehalf)
}

// end closes gone: a response for the attempt finds nothing from now on.
func (it *atItem) end() { it.goneOnce.Do(func() { close(it.gone) }) }

// isFabricated: a completion by ID took the attempt, which no worker had.
func (it *atItem) isFabricated() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.fabricated
}

type atResult struct {
	completed *workflowservice.RespondActivityTaskCompletedRequest
	failed    *workflowservice.RespondActivityTaskFailedRequest
	canceled  *workflowservice.RespondActivityTaskCanceledRequest
	ack       chan error // answered once the attempt's outcome is recorded
}

func (it *atItem) take(identity string) {
	it.once.Do(func() {
		now := time.Now().UTC()
		it.mu.Lock()
		it.identity, it.startedAt, it.lastBeat = identity, now, now
		it.mu.Unlock()
		it.resp.StartedTime = timestamppb.New(now)
		close(it.taken)
	})
}

// beat records a heartbeat and answers whether cancellation was requested.
// As on a Temporal server, its details replace the earlier ones, even when
// there are none, and an identity it names is the attempt's last worker.
func (it *atItem) beat(details *commonpb.Payloads, identity string) bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	it.lastBeat = time.Now().UTC()
	it.beatAt, it.details = it.lastBeat, details
	if identity != "" {
		it.beatBy = identity
	}
	return it.cancelReq
}

// lastWorker is the identity Describe shows for the attempt: that of the
// last heartbeat that named one, else the worker's that took it.
func (it *atItem) lastWorker() string {
	it.mu.Lock()
	defer it.mu.Unlock()
	return cmp.Or(it.beatBy, it.identity)
}

// heartbeat is the attempt's last heartbeat: its time (zero if there was
// none) and its details.
func (it *atItem) heartbeat() (at time.Time, details *commonpb.Payloads) {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.beatAt, it.details
}

func (it *atItem) requestCancel() {
	it.mu.Lock()
	it.cancelReq = true
	it.mu.Unlock()
}

func (it *atItem) snapshot() (identity string, startedAt, lastBeat time.Time) {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.identity, it.startedAt, it.lastBeat
}

func (f *Frontend) addWT(it *wtItem) {
	f.mu.Lock()
	f.wts[it.token] = it
	if it.started != nil {
		f.inflight[it.runID] = it
	}
	f.mu.Unlock()
}

func (f *Frontend) dropWT(it *wtItem) {
	f.mu.Lock()
	if f.wts[it.token] == it {
		delete(f.wts, it.token)
	}
	if f.inflight[it.runID] == it {
		delete(f.inflight, it.runID)
	}
	f.mu.Unlock()
}

// endWT ends a task: a response for it finds nothing from now on.
func (f *Frontend) endWT(it *wtItem) {
	f.dropWT(it)
	close(it.gone)
}

// rearmWT puts back a task whose response the server dropped: it takes
// another response, and it is in flight again for history reads.
func (f *Frontend) rearmWT(it *wtItem) {
	f.mu.Lock()
	f.wts[it.token] = it
	f.inflight[it.runID] = it
	f.mu.Unlock()
}

// claimWT takes the waiting task a response is for; a second response for
// the same token finds nothing.
func (f *Frontend) claimWT(token []byte) *wtItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.wts[string(token)]
	delete(f.wts, string(token))
	return it
}

func (f *Frontend) addAT(it *atItem) {
	f.mu.Lock()
	f.ats[it.token] = it
	f.mu.Unlock()
}

func (f *Frontend) dropAT(it *atItem) {
	f.mu.Lock()
	if f.ats[it.token] == it {
		delete(f.ats, it.token)
	}
	f.mu.Unlock()
}

// runTerminated takes the activity tasks of a run that a terminate closed
// off their queues as the terminate commits, before the run's driver stops
// their attempts, and marks the run so that a poll drops the tasks an
// attempt queues until then (atTerminated): no worker gets one after the
// terminate returned, as a Temporal server's matching drops the task of a
// closed run (RecordActivityTaskStarted refuses it). It wakes the history
// long polls of this process too.
func (f *Frontend) runTerminated(runID string) {
	f.mu.Lock()
	if lr := f.runs[runID]; lr != nil {
		lr.terminated.Store(true)
	}
	var its []*atItem
	for _, it := range f.ats {
		if _, r := tokenWorkflowIDs([]byte(it.token)); r == runID && it.q != nil {
			its = append(its, it)
		}
	}
	f.mu.Unlock()
	for _, it := range its {
		it.q.remove(it)
	}
	f.hist.notify() // the terminated event is in the history now
}

// atTerminated reports whether a terminate closed the run of an activity
// task (runTerminated).
func (f *Frontend) atTerminated(it *atItem) bool {
	_, runID := tokenWorkflowIDs([]byte(it.token))
	lr := f.local(runID)
	return lr != nil && lr.terminated.Load()
}

func (f *Frontend) claimAT(token []byte) *atItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.ats[string(token)]
	delete(f.ats, string(token))
	return it
}

// claimQuery is claimWT for a query task's token; a workflow task's token
// stays where it is.
func (f *Frontend) claimQuery(token []byte) *wtItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.wts[string(token)]
	if it == nil || it.resp.GetQuery() == nil {
		return nil
	}
	delete(f.wts, string(token))
	return it
}

func (f *Frontend) lookupAT(token []byte) *atItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ats[string(token)]
}

// takeOnBehalf takes an attempt no worker took for a completion by ID, as a
// Temporal server completes such an activity: no worker gets the attempt
// from now on, and its started event is fabricated (the request's identity,
// no request ID). False when a poller, a timeout or a cancel request got
// the attempt first.
func (f *Frontend) takeOnBehalf(it *atItem, identity string) bool {
	if !it.q.remove(it) || f.claimAT([]byte(it.token)) != it {
		return false
	}
	it.mu.Lock()
	it.fabricated = true
	it.mu.Unlock()
	it.take(identity)
	return true
}

// lookupATByID is the by-ID form of lookupAT: the in-flight attempt of one
// run and activity ID, whether a worker has taken it or not, or the next
// attempt of an activity waiting for its retry (waitRetry).
func (f *Frontend) lookupATByID(wfID, runID, activityID string) *atItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.ats {
		exec := it.resp.GetWorkflowExecution()
		if exec.GetWorkflowId() == wfID && exec.GetRunId() == runID && it.resp.GetActivityId() == activityID {
			return it
		}
	}
	return nil
}

// actKey names an activity of a run by its activity ID, which a Temporal
// server keeps unique among the run's pending activities.
type actKey struct{ wfID, runID, activityID string }

// activityPending notes that a's attempts run (pendingActs); activityDone
// that they ended.
func (f *Frontend) activityPending(wfID, runID string, a *actState) {
	f.mu.Lock()
	f.pendingActs[actKey{wfID, runID, a.attrs.GetActivityId()}] = a
	f.mu.Unlock()
}

func (f *Frontend) activityDone(wfID, runID string, a *actState) {
	k := actKey{wfID, runID, a.attrs.GetActivityId()}
	f.mu.Lock()
	if f.pendingActs[k] == a {
		delete(f.pendingActs, k)
	}
	f.mu.Unlock()
}

// awaitATByID is lookupATByID for a by-ID request. A Temporal server has
// the activity in the run's mutable state until it closes, while here an
// attempt leaves the lookups when it ends, before the next attempt (or the
// wait for its retry) enters them: the request waits for that, at most
// settleWait. nil when the activity is not pending (or the run is not
// driven in this process).
func (f *Frontend) awaitATByID(ctx context.Context, wfID, runID, activityID string) *atItem {
	deadline := time.Now().Add(settleWait)
	for {
		if it := f.lookupATByID(wfID, runID, activityID); it != nil {
			return it
		}
		f.mu.Lock()
		_, pending := f.pendingActs[actKey{wfID, runID, activityID}]
		f.mu.Unlock()
		if !pending || !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// inflightHistory is the history of a run with a workflow task in flight:
// the recorded events and the task's scheduled event, and its started event
// once a worker took the task, as a Temporal server's history has them. It
// copies the started event, which takeWT writes.
func (f *Frontend) inflightHistory(runID string) []*historypb.HistoryEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.inflight[runID]
	if it == nil {
		return nil
	}
	end := it.persistedEnd()
	events := slices.Clone(it.full[:end])
	if last := len(it.full) - 1; end > last {
		events[last] = proto.Clone(it.started).(*historypb.HistoryEvent) // takeWT writes it under f.mu
	}
	return events
}

// setHistory gives the task's response the history it carries to its
// worker, events (the full history, or the events since the last started
// event), as a Temporal server pages it (taskHistory): a later attempt's
// and a speculative task's scheduled and started events, which are not
// written, end the last page. f.mu is held, or the task is not out yet.
func (it *wtItem) setHistory(events []*historypb.HistoryEvent) {
	unwritten := 0
	if it.resp.GetAttempt() > 1 || it.speculative {
		unwritten = 2
	}
	it.resp.History, it.resp.NextPageToken = taskHistory(it.runID, events, unwritten, false)
}

// persistedEnd is how many of the task's full history a Temporal server
// has persisted: a later attempt's scheduled and started events are
// transient, a speculative task's are not written yet, and the started
// event is written when a worker takes the task. f.mu is held.
func (it *wtItem) persistedEnd() int {
	last := len(it.full) - 1 // the started event
	if it.resp.GetAttempt() > 1 || it.speculative {
		return last - 1
	}
	select {
	case <-it.taken:
		return len(it.full)
	default:
		return last
	}
}

// pendingTask is the workflow task in flight for runID as a Temporal
// server's DescribeWorkflowExecution shows it (PendingWorkflowTask), with
// the events of its round after event afterID that the server has
// persisted: the inputs it carries and a first attempt's scheduled and
// started events (a later attempt's are transient). A task whose round was
// recorded after afterID is none.
func (f *Frontend) pendingTask(runID string, afterID int64) (*workflowpb.PendingWorkflowTaskInfo, []*historypb.HistoryEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.inflight[runID]
	if it == nil || it.started == nil || it.started.EventId <= afterID {
		return nil, nil
	}
	info := &workflowpb.PendingWorkflowTaskInfo{
		State:                 enumspb.PENDING_WORKFLOW_TASK_STATE_SCHEDULED,
		ScheduledTime:         it.resp.GetScheduledTime(),
		OriginalScheduledTime: it.origScheduled,
		Attempt:               it.resp.GetAttempt(),
	}
	persisted := it.full[:len(it.full)-1] // the started event once taken
	select {
	case <-it.taken:
		info.State = enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED
		info.StartedTime = proto.Clone(it.started.EventTime).(*timestamppb.Timestamp)
		persisted = it.full
	default:
	}
	if info.Attempt > 1 || it.speculative {
		persisted = it.full[:len(it.full)-2]
	}
	var events []*historypb.HistoryEvent
	for _, e := range persisted {
		if e.EventId > afterID {
			if e == it.started {
				e = proto.Clone(e).(*historypb.HistoryEvent) // takeWT writes it under f.mu
			}
			events = append(events, e)
		}
	}
	return info, events
}

// cancelPending reports whether a cancel request waits in a run's inbox: a
// Temporal server marks the run cancel-requested as soon as it takes the
// request, even while the event is buffered.
func (f *Frontend) cancelPending(ctx context.Context, runID string) (bool, error) {
	pending, err := f.app.Storage().GetPendingChannelMessagesForInstance(ctx, runID, inboxChannel(runID))
	if err != nil {
		return false, err
	}
	for _, m := range pending {
		var im struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(m.Data, &im) == nil && im.Kind == "cancel" {
			return true, nil
		}
	}
	return false, nil
}

// stickyWorkerAvailable reports whether a worker polls a sticky queue, as
// matching's check before it takes a task for one: a poll waits on it, or
// one came in the last 10s. A task for a sticky queue nobody polls goes to
// the normal queue at once.
func (f *Frontend) stickyWorkerAvailable(q string) bool {
	return f.wtQueue(q).polled() ||
		len(f.pollers.list(q, enumspb.TASK_QUEUE_TYPE_WORKFLOW, time.Now().UTC().Add(-stickyPollerWindow))) > 0
}

func (f *Frontend) stickyFor(runID string) (stickyInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	si, ok := f.sticky[runID]
	return si, ok
}

func (f *Frontend) setSticky(runID, q string, lastStarted int64) {
	f.mu.Lock()
	f.sticky[runID] = stickyInfo{queue: q, lastStarted: lastStarted}
	f.mu.Unlock()
}

func (f *Frontend) forgetSticky(runID string) {
	f.mu.Lock()
	delete(f.sticky, runID)
	f.mu.Unlock()
}

// forgetStickyQueue drops the sticky entries of a worker that shut down.
func (f *Frontend) forgetStickyQueue(q string) {
	f.mu.Lock()
	for id, si := range f.sticky {
		if si.queue == q {
			delete(f.sticky, id)
		}
	}
	f.mu.Unlock()
}

// --- runs of this process -----------------------------------------------------

// localRun is a run this process is running.
type localRun struct {
	wake chan struct{} // an inbox message was published in this process
	// idle is set while the run waits for inputs with none taken: no
	// workflow task is in flight and none is due, and a query goes to a
	// worker at once. The driver sets it under f.mu (run.restIdle), as it
	// unblocks the queries the run's registry holds.
	idle atomic.Bool
	// wtAttempt and closeAttempted are a Temporal server's
	// ExecutionInfo.WorkflowTaskAttempt and IsWorkflowCloseAttempted, which
	// its signal and update checks read (workflowClosing, updateBlocked).
	wtAttempt      atomic.Int32
	closeAttempted atomic.Bool
	// histBytes and histCount are the size and length of the history the
	// run recorded (run.histBytes, run.nextID-1), which the history limit
	// checks of requests read (historyStats).
	histBytes, histCount atomic.Int64
	// What a history read waits for the driver to take in (awaitSettled):
	// pokes counts f.poke's calls, answers the RPCs the driver answered,
	// outcomes the activity outcomes a worker was told are recorded. rest is
	// what the driver had taken in when it last waited.
	pokes, answers, outcomes atomic.Int64
	rest                     atomic.Pointer[restState]
	// tallying is set while the driver counts what waits for the next
	// workflow task (bufferFull), which a request that pokes waits for
	// (awaitTallied).
	tallying atomic.Bool
	// freeze takes a terminate's request to hold the driver still
	// (freezeRun); gone closes when the run stops running in this process.
	freeze chan freezeReq
	gone   chan struct{}
	// terminated is set as a terminate that closed the run commits, before
	// the driver stops: activity polls drop the run's tasks from then on
	// (runTerminated).
	terminated atomic.Bool
	// ended is the last attempt that ended of each activity (by its
	// scheduled event ID), which the run may still be recording
	// (run.attempt). A Temporal server changes an activity's info in the
	// write that ends the attempt: the pending view shows the attempt as
	// ended when its history read does not have it yet.
	endedMu sync.Mutex
	ended   map[int64]endedAttempt
}

type endedAttempt struct {
	n   int32
	res attemptResult
}

// attemptEnded notes that attempt n of the activity scheduled at sched
// ended with res (localRun.ended).
func (lr *localRun) attemptEnded(sched int64, n int32, res attemptResult) {
	res.ack = nil
	lr.endedMu.Lock()
	defer lr.endedMu.Unlock()
	if lr.ended == nil {
		lr.ended = map[int64]endedAttempt{}
	}
	lr.ended[sched] = endedAttempt{n: n, res: res}
}

// endedAttempt is how attempt n of the activity scheduled at sched ended,
// if it is the last one that ended (localRun.ended).
func (lr *localRun) endedAttempt(sched int64, n int32) (attemptResult, bool) {
	if lr == nil {
		return attemptResult{}, false
	}
	lr.endedMu.Lock()
	defer lr.endedMu.Unlock()
	e, ok := lr.ended[sched]
	if !ok || e.n != n {
		return attemptResult{}, false
	}
	return e.res, true
}

// workflowClosing is a Temporal server's IsWorkflowCloseAttempted() &&
// HasStartedWorkflowTask() for a run of this process: its last workflow
// task tried to close it and failed with UNHANDLED_COMMAND, and a worker has
// the task after it, which most likely closes it again. Signals and updates
// then wait (ErrWorkflowClosing), so that they do not fail that task too.
func (f *Frontend) workflowClosing(runID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	lr, it := f.runs[runID], f.inflight[runID]
	if lr == nil || it == nil || !lr.closeAttempted.Load() {
		return false
	}
	select {
	case <-it.taken:
		return true
	default:
		return false
	}
}

// errWorkflowClosing is a Temporal server's ErrWorkflowClosing.
// minimalReuseInterval is Options.WorkflowIDReuseMinimalInterval, zero
// when there is none.
func (f *Frontend) minimalReuseInterval() time.Duration {
	return max(time.Duration(f.reuseInterval.Load()), 0)
}

func errWorkflowClosing() error {
	return &serviceerror.ResourceExhausted{
		Cause:   enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW,
		Scope:   enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		Message: "workflow operation can not be applied because workflow is closing",
	}
}

// failUpdateWorkflowTaskAttemptCount is the server's: an update to a run
// whose workflow task keeps failing fails at once.
const failUpdateWorkflowTaskAttemptCount = 3

// updateBlocked is a Temporal server's check before it admits an update to
// an open run of this process: none while its workflow task keeps failing
// (the update would fail with it), nor while it closes (workflowClosing).
func (f *Frontend) updateBlocked(runID string) error {
	if lr := f.local(runID); lr != nil && lr.wtAttempt.Load() >= failUpdateWorkflowTaskAttemptCount {
		f.log.Info("Fail update fast due to WorkflowTask in failed state.", "run", runID)
		return serviceerror.NewWorkflowNotReady("Unable to perform workflow execution update due to Workflow Task in failed state.")
	}
	if f.workflowClosing(runID) {
		f.log.Info("Fail update because workflow is closing.", "run", runID)
		return errWorkflowClosing()
	}
	return nil
}

// register marks a run as running in this process until release, which
// tells whether the run closed. The queries its registry holds then look at
// the run again (queryRetry), unless it closed: a Temporal server keeps
// buffered the queries that no completion of a workflow task answered or
// unblocked before the run closed (a terminate, a run timeout), until
// their deadline.
func (f *Frontend) register(runID string) (lr *localRun, release func(closed bool)) {
	lr = &localRun{wake: make(chan struct{}, 1), freeze: make(chan freezeReq), gone: make(chan struct{})}
	f.mu.Lock()
	f.runs[runID] = lr
	f.mu.Unlock()
	return lr, func(closed bool) {
		f.mu.Lock()
		if f.runs[runID] == lr {
			delete(f.runs, runID)
			if !closed {
				f.endQueriesLocked(runID, queryRetry, nil)
			}
		}
		f.mu.Unlock()
		close(lr.gone)
	}
}

func (f *Frontend) local(runID string) *localRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[runID]
}

// poke tells a run of this process that its inbox has a new message.
func (f *Frontend) poke(runID string) {
	if lr := f.local(runID); lr != nil {
		lr.pokes.Add(1) // before the wake: the driver reads the count once it woke (awaitSettled)
		select {
		case lr.wake <- struct{}{}:
		default:
		}
	}
}

// recheckSuspended makes sure a run that just suspended is resumed when a
// message reached its inbox while it registered its wait: romancy then
// leaves the instance running and unlocked for a resumption to take, and
// the resumption loop may be in a long backoff.
func (f *Frontend) recheckSuspended(runID string) {
	go func() {
		time.Sleep(50 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pending, err := f.app.Storage().GetPendingChannelMessagesForInstance(ctx, runID, inboxChannel(runID))
		if err == nil && len(pending) > 0 {
			f.app.WakeResumption()
		}
	}()
}

// speculativeWT reports whether a workflow task's events are not in the
// history yet (wtItem.speculative).
func (f *Frontend) speculativeWT(it *wtItem) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return it.speculative
}
