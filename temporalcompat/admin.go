package temporalcompat

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ServerVersion is the version string this frontend reports.
const ServerVersion = "romancy-temporal-frontend-spike"

// clusterName is the one cluster's name, as on a Temporal dev server.
const clusterName = "active"

func (s *service) GetSystemInfo(context.Context, *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	return &workflowservice.GetSystemInfoResponse{
		ServerVersion: ServerVersion,
		// As a Temporal server's, which reports Nexus only with its HTTP
		// API, which this frontend does not serve.
		Capabilities: &workflowservice.GetSystemInfoResponse_Capabilities{
			SignalAndQueryHeader:            true,
			InternalErrorDifferentiation:    true,
			ActivityFailureIncludeHeartbeat: true,
			SupportsSchedules:               true,
			EncodedFailureAttributes:        true,
			UpsertMemo:                      true,
			EagerWorkflowStart:              true,
			SdkMetadata:                     true,
			BuildIdBasedVersioning:          true,
			CountGroupByExecutionStatus:     true,
		},
	}, nil
}

func (s *service) GetClusterInfo(context.Context, *workflowservice.GetClusterInfoRequest) (*workflowservice.GetClusterInfoResponse, error) {
	return &workflowservice.GetClusterInfoResponse{
		SupportedClients:  map[string]string{},
		ServerVersion:     ServerVersion,
		ClusterId:         uuid.NewSHA1(uuid.NameSpaceOID, []byte("romancy-temporalcompat-cluster")).String(),
		ClusterName:       clusterName,
		HistoryShardCount: 1,
		PersistenceStore:  "romancy",
		VisibilityStore:   "romancy",
	}, nil
}

func namespaceDescription(ns string, opts Options) *workflowservice.DescribeNamespaceResponse {
	return &workflowservice.DescribeNamespaceResponse{
		NamespaceInfo: &namespacepb.NamespaceInfo{
			Name: ns, State: enumspb.NAMESPACE_STATE_REGISTERED, Id: namespaceID(ns),
			// Updates are served. Capabilities that change how the SDK
			// behaves (polls completing on shutdown) stay off.
			Capabilities: &namespacepb.NamespaceInfo_Capabilities{
				EagerWorkflowStart: opts.EnableEagerWorkflowStart, SyncUpdate: true, AsyncUpdate: true,
			},
			// Later servers report these limits; the SDK's worker then
			// checks its own payloads against them.
			Limits: &namespacepb.NamespaceInfo_Limits{
				BlobSizeLimitError: int64(opts.BlobSizeLimitError),
				MemoSizeLimitError: int64(opts.MemoSizeLimitError),
			},
		},
		Config: &namespacepb.NamespaceConfig{WorkflowExecutionRetentionTtl: durationpb.New(72 * time.Hour)},
		ReplicationConfig: &replicationpb.NamespaceReplicationConfig{
			ActiveClusterName: clusterName, Clusters: []*replicationpb.ClusterReplicationConfig{{ClusterName: clusterName}},
			State: enumspb.REPLICATION_STATE_NORMAL,
		},
	}
}

func (s *service) DescribeNamespace(_ context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
	ns := s.f.opts.Namespace
	if name := req.GetNamespace(); name != "" && name != ns {
		return nil, serviceerror.NewNamespaceNotFound(name)
	}
	if id := req.GetId(); id != "" && id != namespaceID(ns) {
		return nil, serviceerror.NewNamespaceNotFound(id)
	}
	return namespaceDescription(ns, s.f.opts), nil
}

func (s *service) ListNamespaces(context.Context, *workflowservice.ListNamespacesRequest) (*workflowservice.ListNamespacesResponse, error) {
	return &workflowservice.ListNamespacesResponse{
		Namespaces:    []*workflowservice.DescribeNamespaceResponse{namespaceDescription(s.f.opts.Namespace, s.f.opts)},
		NextPageToken: []byte{},
	}, nil
}

func (s *service) RegisterNamespace(_ context.Context, req *workflowservice.RegisterNamespaceRequest) (*workflowservice.RegisterNamespaceResponse, error) {
	if req.GetNamespace() == s.f.opts.Namespace {
		return nil, serviceerror.NewNamespaceAlreadyExists("namespace already exists")
	}
	return nil, serviceerror.NewInvalidArgumentf("this frontend serves only namespace %q", s.f.opts.Namespace)
}

// DescribeTaskQueue reports the pollers this process has seen and the
// tasks it has queued and not handed out, in the current form (ReportStats)
// and in the two deprecated ones that tools still use: the legacy
// TaskQueueStatus and the enhanced mode's VersionsInfo. There is no
// cluster-wide poller registry: pollers of another frontend process are not
// listed.
//
// The current form takes a partition's name, as a Temporal server's does.
// A task queue here has one partition, its root: every poller and task is
// there, and another partition (/_sys/<task queue>/<n>) is empty.
func (s *service) DescribeTaskQueue(_ context.Context, req *workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	enhanced := req.GetApiMode() == enumspb.DESCRIBE_TASK_QUEUE_MODE_ENHANCED //nolint:staticcheck // deprecated, and tools still send it
	// As a Temporal server's frontend (DescribeTaskQueue).
	if err := validatePartition(req.GetTaskQueue(), enhanced); err != nil {
		return nil, err
	}
	tq := req.GetTaskQueue()
	name := tq.GetName()
	if enhanced {
		switch {
		case tq.GetKind() == enumspb.TASK_QUEUE_KIND_STICKY:
			return nil, serviceerror.NewInvalidArgument("Enhanced DescribeTaskQueue is not valid for a sticky queue, use api_mode=UNSPECIFIED or a normal queue.")
		case tq.GetNormalName() != "":
			return nil, serviceerror.NewInvalidArgument("Task Queue Partition invalid, use a different Task Queue or Task Queue Type")
		}
		return s.f.describeTaskQueueEnhanced(req, name), nil
	}
	// As a Temporal server's matching service (DescribeTaskQueue, from
	// tqid.PartitionFromProto on).
	base, partition, err := partitionOf(name)
	if err != nil {
		return nil, err
	}
	if tq.GetNormalName() != "" && tq.GetKind() != enumspb.TASK_QUEUE_KIND_STICKY {
		return nil, serviceerror.NewInvalidArgumentf("only sticky queues can have normal name. tq: %s, normal name: %s", base, tq.GetNormalName())
	}
	typ := req.GetTaskQueueType()
	if typ == enumspb.TASK_QUEUE_TYPE_UNSPECIFIED {
		typ = enumspb.TASK_QUEUE_TYPE_WORKFLOW
	}
	res := &workflowservice.DescribeTaskQueueResponse{}
	var backlog int64
	if partition == 0 {
		res.Pollers, backlog = s.f.pollerInfos(name, typ), s.f.backlog(name, typ)
	}
	if req.GetIncludeTaskQueueStatus() { //nolint:staticcheck // deprecated, and legacy tools ask for it
		res.TaskQueueStatus = &taskqueuepb.TaskQueueStatus{BacklogCountHint: backlog} //nolint:staticcheck // as above
	}
	if req.GetReportStats() {
		if partition != 0 {
			return nil, serviceerror.NewInvalidArgument("DescribeTaskQueue stats are only supported for the root partition")
		}
		res.Stats = s.f.queueStats(name, typ)
	}
	return res, nil
}

// describeTaskQueueEnhanced answers the deprecated enhanced mode: the
// unversioned queue (the empty build ID) with the types asked for.
func (f *Frontend) describeTaskQueueEnhanced(req *workflowservice.DescribeTaskQueueRequest, name string) *workflowservice.DescribeTaskQueueResponse {
	types := req.GetTaskQueueTypes() //nolint:staticcheck // the enhanced mode's own field
	if len(types) == 0 {
		types = []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY}
	}
	info := &taskqueuepb.TaskQueueVersionInfo{TypesInfo: map[int32]*taskqueuepb.TaskQueueTypeInfo{}}
	for _, typ := range types {
		ti := &taskqueuepb.TaskQueueTypeInfo{}
		if req.GetReportPollers() { //nolint:staticcheck // the enhanced mode's own field
			ti.Pollers = f.pollerInfos(name, typ)
		}
		if req.GetReportStats() {
			ti.Stats = f.queueStats(name, typ)
		}
		info.TypesInfo[int32(typ)] = ti
	}
	return &workflowservice.DescribeTaskQueueResponse{VersionsInfo: map[string]*taskqueuepb.TaskQueueVersionInfo{"": info}} //nolint:staticcheck // the enhanced mode's answer
}

// pollerInfos are the pollers of a queue and task type seen in the last
// five minutes, newest first.
func (f *Frontend) pollerInfos(name string, typ enumspb.TaskQueueType) []*taskqueuepb.PollerInfo {
	seen := f.pollers.list(name, typ, time.Now().Add(-5*time.Minute))
	pollers := make([]*taskqueuepb.PollerInfo, 0, len(seen))
	for _, p := range seen {
		pollers = append(pollers, &taskqueuepb.PollerInfo{
			Identity: p.identity, LastAccessTime: timestamppb.New(p.at), RatePerSecond: 100000,
		})
	}
	return pollers
}

func (f *Frontend) queueStats(name string, typ enumspb.TaskQueueType) *taskqueuepb.TaskQueueStats {
	return &taskqueuepb.TaskQueueStats{ApproximateBacklogCount: f.backlog(name, typ), ApproximateBacklogAge: durationpb.New(0)}
}

// backlog counts the tasks of a queue that this process has queued and
// not handed out.
func (f *Frontend) backlog(name string, typ enumspb.TaskQueueType) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch typ {
	case enumspb.TASK_QUEUE_TYPE_WORKFLOW:
		if q := f.wtq[name]; q != nil {
			return int64(q.backlog())
		}
	case enumspb.TASK_QUEUE_TYPE_ACTIVITY:
		if q := f.atq[name]; q != nil {
			return int64(q.backlog())
		}
	}
	return 0
}

// backlog is the number of tasks queued and not taken.
func (q *queue[T]) backlog() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// reverseHistoryToken is the opaque page token of
// GetWorkflowExecutionHistoryReverse: BelowEventID is the event ID the next
// page starts below.
type reverseHistoryToken struct {
	RunID        string `json:"run_id"`
	BelowEventID int64  `json:"below_event_id"`
}

func (s *service) GetWorkflowExecutionHistoryReverse(ctx context.Context, req *workflowservice.GetWorkflowExecutionHistoryReverseRequest) (*workflowservice.GetWorkflowExecutionHistoryReverseResponse, error) {
	if err := validateExecution(req.GetExecution()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	exec := req.GetExecution()
	runID := exec.GetRunId()
	if runID == "" {
		var err error
		if runID, err = s.f.currentRun(ctx, exec.GetWorkflowId()); err != nil {
			return nil, err
		}
	}
	s.f.awaitSettled(ctx, runID)
	v, err := s.f.view(ctx, exec.GetWorkflowId(), runID)
	if err != nil {
		return nil, err
	}

	below := int64(math.MaxInt64)
	if len(req.GetNextPageToken()) > 0 {
		var token reverseHistoryToken
		if err := json.Unmarshal(req.GetNextPageToken(), &token); err != nil || token.RunID != runID || token.BelowEventID <= 0 {
			return nil, serviceerror.NewInvalidArgumentf("invalid next page token")
		}
		below = token.BelowEventID
	}
	size := int(req.GetMaximumPageSize())
	if size <= 0 {
		size = maxPageSize
	}

	page := make([]*historypb.HistoryEvent, 0, size)
	more := false
	for i := len(v.events) - 1; i >= 0; i-- {
		ev := v.events[i]
		if ev.GetEventId() >= below {
			continue
		}
		if len(page) == size {
			more = true
			break
		}
		page = append(page, ev)
	}
	page, _, err = s.f.typedEvents(ctx, page)
	if err != nil {
		return nil, err
	}
	res := &workflowservice.GetWorkflowExecutionHistoryReverseResponse{History: &historypb.History{Events: page}}
	if more && len(page) > 0 {
		next, err := json.Marshal(reverseHistoryToken{RunID: runID, BelowEventID: page[len(page)-1].GetEventId()})
		if err != nil {
			return nil, err
		}
		res.NextPageToken = next
	}
	return res, nil
}

func (s *service) DeleteWorkflowExecution(ctx context.Context, req *workflowservice.DeleteWorkflowExecutionRequest) (*workflowservice.DeleteWorkflowExecutionResponse, error) {
	if err := validateExecution(req.GetWorkflowExecution()); err != nil {
		return nil, err
	}
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	exec := req.GetWorkflowExecution()
	wfID := exec.GetWorkflowId()
	ns := s.f.opts.Namespace
	err := s.f.inTx(ctx, func(tx context.Context) error {
		st := s.store()
		path := wfPath(ns, wfID)
		rec, wfVersion, err := lockRecord[wfRecord](tx, st, path)
		if err != nil {
			return err
		}
		runID := exec.GetRunId()
		if runID == "" {
			if rec == nil {
				return errWorkflowNotFound(wfID, "")
			}
			runID = rec.RunID
		}

		runRecPath := runPath(ns, runID)
		runRec, err := readRecord[runRecord](tx, st, runRecPath)
		if err != nil {
			return err
		}
		notFound := serviceerror.NewNotFoundf("workflow execution not found for workflow ID %q and run ID %q", wfID, runID)
		if runRec == nil || runRec.WorkflowID != wfID || runRec.Namespace != ns {
			return notFound
		}

		current := rec != nil && rec.RunID == runID
		if current && rec.Open {
			if err := s.f.terminateIn(tx, rec, "Delete workflow execution", "", nil, nil); err != nil {
				return err
			}
			rec.Open, rec.Status = false, statusTerminated
			if err := writeRecord(tx, st, path, rec, wfVersion); err != nil {
				return err
			}
			wfVersion++
		}

		// Delete under the visibility record's lock, so a close or upsert
		// racing this transaction is serialized with the delete.
		lockedRun, runVersion, err := lockRecord[runRecord](tx, st, runRecPath)
		if err != nil {
			return err
		}
		if lockedRun == nil || lockedRun.WorkflowID != wfID || lockedRun.Namespace != ns {
			return notFound
		}
		if err := st.FSDelete(tx, runRecPath, runVersion); err != nil {
			return err
		}
		if current {
			if err := st.FSDelete(tx, path, wfVersion); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &workflowservice.DeleteWorkflowExecutionResponse{}, nil
}
