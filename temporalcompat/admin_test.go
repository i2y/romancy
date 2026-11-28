package temporalcompat_test

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/temporalcompat"
)

func adminEcho(_ context.Context, value string) (string, error) { return "echo " + value, nil }

func adminActivityWorkflow(ctx workflow.Context, value string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
	var out string
	if err := workflow.ExecuteActivity(ctx, adminEcho, value).Get(ctx, &out); err != nil {
		return "", err
	}
	return out, nil
}

func adminWaitWorkflow(ctx workflow.Context) error {
	workflow.GetSignalChannel(ctx, "done").Receive(ctx, nil)
	return nil
}

func registerAdminWorkflows(reg worker.Registry) {
	reg.RegisterWorkflow(adminActivityWorkflow)
	reg.RegisterWorkflow(adminWaitWorkflow)
	reg.RegisterActivity(adminEcho)
}

// newTCPEnv is newEnv, except that the SDK client and worker use a TCP
// listener instead of the in-memory bufconn.
func newTCPEnv(t *testing.T, opts worker.Options, register func(worker.Registry)) *env {
	t.Helper()
	dir := t.TempDir()
	app := romancy.NewApp(
		romancy.WithDatabase(filepath.Join(dir, "t.db")),
		romancy.WithWorkerID("w1"),
		romancy.WithMessageCheckInterval(200*time.Millisecond),
		romancy.WithWorkflowResumptionInterval(200*time.Millisecond),
	)
	fe := temporalcompat.New(app, temporalcompat.Options{
		TaskQueues: []string{testTaskQueue},
		Logger:     testLogger(),
	})
	fe.Start()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fe.Stop()
		t.Fatalf("listen tcp: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- fe.Serve(lis) }()
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		fe.Stop()
		t.Fatalf("start romancy app: %v", err)
	}
	c, err := client.Dial(client.Options{HostPort: lis.Addr().String()})
	if err != nil {
		fe.Stop()
		_ = app.Shutdown(context.Background())
		t.Fatalf("dial temporal frontend over tcp: %v", err)
	}
	w := worker.New(c, testTaskQueue, opts)
	if register != nil {
		register(w)
	}
	if err := w.Start(); err != nil {
		c.Close()
		fe.Stop()
		_ = app.Shutdown(context.Background())
		t.Fatalf("start temporal worker: %v", err)
	}
	e := &env{app: app, frontend: fe, client: c, worker: w}
	t.Cleanup(func() {
		w.Stop()
		c.Close()
		fe.Stop()
		_ = app.Shutdown(context.Background())
		if err := <-serveErr; err != nil {
			t.Errorf("serve tcp: %v", err)
		}
	})
	return e
}

func asServiceError(err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		if converted := serviceerror.FromStatus(st); converted != nil {
			return converted
		}
	}
	return err
}

func requireNotFound(t *testing.T, err error, what string) {
	t.Helper()
	var nf *serviceerror.NotFound
	if !errors.As(asServiceError(err), &nf) {
		t.Fatalf("%s: %v, want NotFound", what, err)
	}
}

func requireInvalidArgument(t *testing.T, err error, what string) {
	t.Helper()
	var invalid *serviceerror.InvalidArgument
	if !errors.As(asServiceError(err), &invalid) {
		t.Fatalf("%s: %v, want InvalidArgument", what, err)
	}
}

func requireNamespaceNotFound(t *testing.T, err error, what string) {
	t.Helper()
	var nf *serviceerror.NamespaceNotFound
	if !errors.As(asServiceError(err), &nf) {
		t.Fatalf("%s: %v, want NamespaceNotFound", what, err)
	}
}

func requireNamespaceAlreadyExists(t *testing.T, err error, what string) {
	t.Helper()
	var exists *serviceerror.NamespaceAlreadyExists
	if !errors.As(asServiceError(err), &exists) {
		t.Fatalf("%s: %v, want NamespaceAlreadyExists", what, err)
	}
}

func TestTCPFrontend(t *testing.T) {
	t.Parallel()
	e := newTCPEnv(t, worker.Options{}, registerAdminWorkflows)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "tcp-activity"}, adminActivityWorkflow, "tcp")
	var got string
	if err := getWorkflowResult(t, run, &got); err != nil {
		t.Fatal(err)
	}
	if got != "echo tcp" {
		t.Fatalf("result = %q, want %q", got, "echo tcp")
	}
}

func TestSearchAttributesAdmin(t *testing.T) {
	t.Parallel()
	e := newTCPEnv(t, worker.Options{}, registerAdminWorkflows)
	op := e.client.OperatorService()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()
	add := func(attrs map[string]enumspb.IndexedValueType) error {
		_, err := op.AddSearchAttributes(ctx, &operatorservice.AddSearchAttributesRequest{
			Namespace: temporalcompat.Namespace, SearchAttributes: attrs,
		})
		return err
	}
	list := func() *operatorservice.ListSearchAttributesResponse {
		t.Helper()
		res, err := op.ListSearchAttributes(ctx, &operatorservice.ListSearchAttributesRequest{Namespace: temporalcompat.Namespace})
		if err != nil {
			t.Fatalf("list search attributes: %v", err)
		}
		return res
	}

	if err := add(map[string]enumspb.IndexedValueType{"CustomAttr1": enumspb.INDEXED_VALUE_TYPE_KEYWORD}); err != nil {
		t.Fatalf("add CustomAttr1: %v", err)
	}
	if got := list().GetCustomAttributes()["CustomAttr1"]; got != enumspb.INDEXED_VALUE_TYPE_KEYWORD {
		t.Fatalf("CustomAttr1 type = %v, want KEYWORD", got)
	}
	if err := add(map[string]enumspb.IndexedValueType{"CustomAttr1": enumspb.INDEXED_VALUE_TYPE_KEYWORD}); err != nil {
		t.Fatalf("add CustomAttr1 again with the same type: %v", err)
	}
	requireInvalidArgument(t, add(map[string]enumspb.IndexedValueType{"CustomAttr1": enumspb.INDEXED_VALUE_TYPE_INT}), "add CustomAttr1 with another type")
	requireInvalidArgument(t, add(map[string]enumspb.IndexedValueType{"WorkflowId": enumspb.INDEXED_VALUE_TYPE_KEYWORD}), "add a system attribute")

	key := temporal.NewSearchAttributeKeyKeyword("CustomAttr1")
	run := startWorkflow(t, e, client.StartWorkflowOptions{
		ID:                    "search-attr-run",
		TypedSearchAttributes: temporal.NewSearchAttributes(key.ValueSet("x")),
	}, adminActivityWorkflow, "sa")
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	found, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: "CustomAttr1 = 'x'"})
	if err != nil {
		t.Fatalf("list by CustomAttr1: %v", err)
	}
	if len(found.GetExecutions()) != 1 || found.GetExecutions()[0].GetExecution().GetWorkflowId() != "search-attr-run" {
		t.Fatalf("list by CustomAttr1 = %v", found.GetExecutions())
	}

	remove := func(names ...string) error {
		_, err := op.RemoveSearchAttributes(ctx, &operatorservice.RemoveSearchAttributesRequest{
			Namespace: temporalcompat.Namespace, SearchAttributes: names,
		})
		return err
	}
	if err := remove("CustomAttr1"); err != nil {
		t.Fatalf("remove CustomAttr1: %v", err)
	}
	if _, ok := list().GetCustomAttributes()["CustomAttr1"]; ok {
		t.Fatalf("CustomAttr1 is still registered: %v", list().GetCustomAttributes())
	}
	requireNotFound(t, remove("CustomAttr1"), "remove CustomAttr1 again")
	requireInvalidArgument(t, remove("CustomKeywordField"), "remove a configured dev-server attribute")
}

func TestClusterAndNamespacesAdmin(t *testing.T) {
	t.Parallel()
	e := newTCPEnv(t, worker.Options{}, registerAdminWorkflows)
	ws := e.client.WorkflowService()
	ctx, cancel := rpcCtx(10 * time.Second)
	defer cancel()

	system, err := ws.GetSystemInfo(ctx, &workflowservice.GetSystemInfoRequest{})
	if err != nil {
		t.Fatalf("get system info: %v", err)
	}
	if system.GetServerVersion() == "" || system.GetCapabilities() == nil {
		t.Fatalf("system info = %v", system)
	}
	cluster, err := ws.GetClusterInfo(ctx, &workflowservice.GetClusterInfoRequest{})
	if err != nil {
		t.Fatalf("get cluster info: %v", err)
	}
	wantClusterID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("romancy-temporalcompat-cluster")).String()
	if cluster.GetServerVersion() != system.GetServerVersion() || cluster.GetClusterName() != "active" ||
		cluster.GetClusterId() != wantClusterID || cluster.GetHistoryShardCount() != 1 ||
		cluster.GetPersistenceStore() != "romancy" || cluster.GetVisibilityStore() != "romancy" || len(cluster.GetSupportedClients()) != 0 {
		t.Fatalf("cluster info = %v", cluster)
	}

	namespaces, err := ws.ListNamespaces(ctx, &workflowservice.ListNamespacesRequest{})
	if err != nil {
		t.Fatalf("list namespaces: %v", err)
	}
	if len(namespaces.GetNamespaces()) != 1 || len(namespaces.GetNextPageToken()) != 0 {
		t.Fatalf("namespaces = %v", namespaces)
	}
	info := namespaces.GetNamespaces()[0]
	if info.GetNamespaceInfo().GetName() != temporalcompat.Namespace {
		t.Fatalf("namespace = %v", info)
	}
	byID, err := ws.DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Id: info.GetNamespaceInfo().GetId()})
	if err != nil {
		t.Fatalf("describe namespace by ID: %v", err)
	}
	if byID.GetNamespaceInfo().GetName() != temporalcompat.Namespace {
		t.Fatalf("describe by ID = %v", byID)
	}
	_, err = ws.DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: "missing"})
	requireNamespaceNotFound(t, err, "describe unknown namespace")

	_, err = ws.RegisterNamespace(ctx, &workflowservice.RegisterNamespaceRequest{Namespace: temporalcompat.Namespace})
	requireNamespaceAlreadyExists(t, err, "register default namespace")
	_, err = ws.RegisterNamespace(ctx, &workflowservice.RegisterNamespaceRequest{Namespace: "other"})
	requireInvalidArgument(t, err, "register another namespace")
}

func TestDescribeTaskQueueAdmin(t *testing.T) {
	t.Parallel()
	const identity = "admin-test-worker"
	e := newTCPEnv(t, worker.Options{Identity: identity}, registerAdminWorkflows)
	ws := e.client.WorkflowService()
	describe := func(queue string, typ enumspb.TaskQueueType) (*workflowservice.DescribeTaskQueueResponse, error) {
		ctx, cancel := rpcCtx(3 * time.Second)
		defer cancel()
		return ws.DescribeTaskQueue(ctx, &workflowservice.DescribeTaskQueueRequest{
			Namespace:              temporalcompat.Namespace,
			TaskQueue:              &taskqueuepb.TaskQueue{Name: queue},
			TaskQueueType:          typ,
			ReportStats:            true,
			IncludeTaskQueueStatus: true, //nolint:staticcheck // the legacy field that older tools ask for
		})
	}
	hasPoller := func(res *workflowservice.DescribeTaskQueueResponse) bool {
		for _, p := range res.GetPollers() {
			if p.GetIdentity() == identity && p.GetLastAccessTime() != nil && p.GetRatePerSecond() == 100000 {
				return true
			}
		}
		return false
	}
	for _, typ := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		waitForCondition(t, "poller of type "+typ.String(), 5*time.Second, func() (bool, error) {
			res, err := describe(testTaskQueue, typ)
			if err != nil {
				return false, err
			}
			return hasPoller(res), nil
		})
		res, err := describe(testTaskQueue, typ)
		if err != nil {
			t.Fatalf("describe %s queue: %v", typ, err)
		}
		if res.GetTaskQueueStatus() == nil || res.GetStats() == nil { //nolint:staticcheck // the legacy field that older tools ask for
			t.Fatalf("describe %s queue has no task queue status or stats", typ)
		}
	}
	// The deprecated enhanced mode: the unversioned queue's types.
	ctx, cancel := rpcCtx(3 * time.Second)
	defer cancel()
	enhanced, err := ws.DescribeTaskQueue(ctx, &workflowservice.DescribeTaskQueueRequest{
		Namespace: temporalcompat.Namespace, TaskQueue: &taskqueuepb.TaskQueue{Name: testTaskQueue},
		ApiMode:       enumspb.DESCRIBE_TASK_QUEUE_MODE_ENHANCED, //nolint:staticcheck // the deprecated mode some tools use
		ReportPollers: true,                                      //nolint:staticcheck // as above
		ReportStats:   true,
	})
	if err != nil {
		t.Fatalf("describe in enhanced mode: %v", err)
	}
	unversioned := enhanced.GetVersionsInfo()[""] //nolint:staticcheck // as above
	for _, typ := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		ti := unversioned.GetTypesInfo()[int32(typ)]
		if ti.GetStats() == nil || !hasPoller(&workflowservice.DescribeTaskQueueResponse{Pollers: ti.GetPollers()}) {
			t.Fatalf("enhanced mode, %s: %v", typ, ti)
		}
	}
	unused, err := describe("unused-queue", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	if err != nil {
		t.Fatalf("describe unused queue: %v", err)
	}
	if len(unused.GetPollers()) != 0 {
		t.Fatalf("unused queue pollers = %v", unused.GetPollers())
	}
}

func TestWorkflowExecutionHistoryReverseAdmin(t *testing.T) {
	t.Parallel()
	e := newTCPEnv(t, worker.Options{}, registerAdminWorkflows)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: "reverse-history"}, adminActivityWorkflow, "reverse")
	if err := getWorkflowResult(t, run, nil); err != nil {
		t.Fatal(err)
	}
	forward := collectHistory(t, e.client, "reverse-history", run.GetRunID())
	if len(forward) < 10 {
		t.Fatalf("history has %d events, want at least 10", len(forward))
	}

	ws := e.client.WorkflowService()
	var reversed []*historypb.HistoryEvent
	var token []byte
	for pages := 0; ; pages++ {
		if pages > len(forward) {
			t.Fatalf("reverse history did not terminate after %d pages", pages)
		}
		ctx, cancel := rpcCtx(5 * time.Second)
		res, err := ws.GetWorkflowExecutionHistoryReverse(ctx, &workflowservice.GetWorkflowExecutionHistoryReverseRequest{
			Namespace:       temporalcompat.Namespace,
			Execution:       &commonpb.WorkflowExecution{WorkflowId: "reverse-history", RunId: run.GetRunID()},
			MaximumPageSize: 3,
			NextPageToken:   token,
		})
		cancel()
		if err != nil {
			t.Fatalf("get reverse history page %d: %v", pages, err)
		}
		reversed = append(reversed, res.GetHistory().GetEvents()...)
		if token = res.GetNextPageToken(); len(token) == 0 {
			break
		}
	}
	if len(reversed) != len(forward) {
		t.Fatalf("reverse history has %d events, want %d", len(reversed), len(forward))
	}
	for i, got := range reversed {
		want := forward[len(forward)-1-i]
		if !proto.Equal(got, want) {
			t.Fatalf("reverse event %d = %v, want %v", i, got, want)
		}
	}

	ctx, cancel := rpcCtx(5 * time.Second)
	defer cancel()
	_, err := ws.GetWorkflowExecutionHistoryReverse(ctx, &workflowservice.GetWorkflowExecutionHistoryReverseRequest{
		Namespace: temporalcompat.Namespace,
		Execution: &commonpb.WorkflowExecution{WorkflowId: "missing", RunId: uuid.NewString()},
	})
	requireNotFound(t, err, "reverse history of an unknown execution")
}

func TestDeleteWorkflowExecutionAdmin(t *testing.T) {
	t.Parallel()
	e := newTCPEnv(t, worker.Options{}, registerAdminWorkflows)
	ws := e.client.WorkflowService()
	deleteExecution := func(workflowID, runID string) error {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.DeleteWorkflowExecution(ctx, &workflowservice.DeleteWorkflowExecutionRequest{
			Namespace:         temporalcompat.Namespace,
			WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
		})
		return err
	}
	describeExecution := func(workflowID, runID string) error {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
			Namespace: temporalcompat.Namespace,
			Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
		})
		return err
	}
	history := func(workflowID, runID string) error {
		ctx, cancel := rpcCtx(5 * time.Second)
		defer cancel()
		_, err := ws.GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace: temporalcompat.Namespace,
			Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
		})
		return err
	}

	// Delete a completed run.
	completedID := "delete-completed"
	completed := startWorkflow(t, e, client.StartWorkflowOptions{ID: completedID}, adminActivityWorkflow, "delete")
	if err := getWorkflowResult(t, completed, nil); err != nil {
		t.Fatal(err)
	}
	completedRunID := completed.GetRunID()
	if err := deleteExecution(completedID, completedRunID); err != nil {
		t.Fatalf("delete completed run: %v", err)
	}
	requireNotFound(t, describeExecution(completedID, completedRunID), "describe deleted completed run")
	requireNotFound(t, history(completedID, completedRunID), "history of deleted completed run")
	ctx, cancel := rpcCtx(5 * time.Second)
	listed, err := e.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: "WorkflowId = '" + completedID + "'"})
	if err != nil {
		cancel()
		t.Fatalf("list deleted run: %v", err)
	}
	counted, err := e.client.CountWorkflow(ctx, &workflowservice.CountWorkflowExecutionsRequest{Query: "WorkflowId = '" + completedID + "'"})
	cancel()
	if err != nil {
		t.Fatalf("count deleted run: %v", err)
	}
	if len(listed.GetExecutions()) != 0 || counted.GetCount() != 0 {
		t.Fatalf("deleted run is still visible: list %v, count %v", listed.GetExecutions(), counted)
	}
	restarted := startWorkflow(t, e, client.StartWorkflowOptions{
		ID:                    completedID,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, adminActivityWorkflow, "again")
	if err := getWorkflowResult(t, restarted, nil); err != nil {
		t.Fatal(err)
	}

	// Delete an open run: it is terminated first, then gone.
	openID := "delete-open"
	openRun := startWorkflow(t, e, client.StartWorkflowOptions{ID: openID}, adminWaitWorkflow)
	if err := deleteExecution(openID, openRun.GetRunID()); err != nil {
		t.Fatalf("delete open run: %v", err)
	}
	requireNotFound(t, describeExecution(openID, openRun.GetRunID()), "describe deleted open run")
	requireNotFound(t, history(openID, openRun.GetRunID()), "history of deleted open run")

	requireNotFound(t, deleteExecution("missing", uuid.NewString()), "delete an unknown run")
}
