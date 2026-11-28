package temporalcompat_test

import (
	"context"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/codes"

	"github.com/i2y/romancy/temporalcompat"
)

// TestDisabledAPIs: RPCs that a Temporal server v1.28.1 with its default
// config refuses get its answers.
func TestDisabledAPIs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	ws := e.client.WorkflowService()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const ns = temporalcompat.Namespace
	const deprecated = "Deployments are deprecated and no longer supported, use Worker Deployments instead"
	const v1 = "Worker versioning v0.1 (Version Set-based, deprecated) is disabled on this namespace."
	const v2 = "Worker versioning v0.2 (Rules-based, deprecated) is disabled on this namespace."
	call := func(f func() error) func() error { return f }
	cases := []struct {
		name string
		call func() error
		code codes.Code
		msg  string
	}{
		{"DescribeDeployment", call(func() error {
			_, err := ws.DescribeDeployment(ctx, &workflowservice.DescribeDeploymentRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, deprecated},
		{"ListDeployments", call(func() error {
			_, err := ws.ListDeployments(ctx, &workflowservice.ListDeploymentsRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, deprecated},
		{"GetCurrentDeployment", call(func() error {
			_, err := ws.GetCurrentDeployment(ctx, &workflowservice.GetCurrentDeploymentRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, deprecated},
		{"SetCurrentDeployment", call(func() error {
			_, err := ws.SetCurrentDeployment(ctx, &workflowservice.SetCurrentDeploymentRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, deprecated},
		{"GetDeploymentReachability", call(func() error {
			_, err := ws.GetDeploymentReachability(ctx, &workflowservice.GetDeploymentReachabilityRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, deprecated},
		{"GetWorkerBuildIdCompatibility", call(func() error {
			_, err := ws.GetWorkerBuildIdCompatibility(ctx, &workflowservice.GetWorkerBuildIdCompatibilityRequest{Namespace: ns, TaskQueue: testTaskQueue})
			return err
		}), codes.PermissionDenied, v1},
		{"UpdateWorkerBuildIdCompatibility", call(func() error {
			_, err := ws.UpdateWorkerBuildIdCompatibility(ctx, &workflowservice.UpdateWorkerBuildIdCompatibilityRequest{Namespace: ns, TaskQueue: testTaskQueue})
			return err
		}), codes.PermissionDenied, v1},
		{"GetWorkerTaskReachability", call(func() error {
			_, err := ws.GetWorkerTaskReachability(ctx, &workflowservice.GetWorkerTaskReachabilityRequest{Namespace: ns})
			return err
		}), codes.PermissionDenied, v2},
		{"GetWorkerVersioningRules", call(func() error {
			_, err := ws.GetWorkerVersioningRules(ctx, &workflowservice.GetWorkerVersioningRulesRequest{Namespace: ns, TaskQueue: testTaskQueue})
			return err
		}), codes.PermissionDenied, v2},
		{"UpdateWorkerVersioningRules", call(func() error {
			_, err := ws.UpdateWorkerVersioningRules(ctx, &workflowservice.UpdateWorkerVersioningRulesRequest{Namespace: ns, TaskQueue: testTaskQueue})
			return err
		}), codes.PermissionDenied, v2},
		{"CreateWorkflowRule", call(func() error {
			_, err := ws.CreateWorkflowRule(ctx, &workflowservice.CreateWorkflowRuleRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method CreateWorkflowRule not supported"},
		{"DescribeWorkflowRule", call(func() error {
			_, err := ws.DescribeWorkflowRule(ctx, &workflowservice.DescribeWorkflowRuleRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method DescribeWorkflowRule not supported"},
		{"DeleteWorkflowRule", call(func() error {
			_, err := ws.DeleteWorkflowRule(ctx, &workflowservice.DeleteWorkflowRuleRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method DeleteWorkflowRule not supported"},
		{"ListWorkflowRules", call(func() error {
			_, err := ws.ListWorkflowRules(ctx, &workflowservice.ListWorkflowRulesRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method ListWorkflowRules not supported"},
		{"RecordWorkerHeartbeat", call(func() error {
			_, err := ws.RecordWorkerHeartbeat(ctx, &workflowservice.RecordWorkerHeartbeatRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method RecordWorkerHeartbeat not supported"},
		{"ListWorkers", call(func() error {
			_, err := ws.ListWorkers(ctx, &workflowservice.ListWorkersRequest{Namespace: ns})
			return err
		}), codes.Unimplemented, "method ListWorkers not supported"},
		{"ListArchivedWorkflowExecutions", call(func() error {
			_, err := ws.ListArchivedWorkflowExecutions(ctx, &workflowservice.ListArchivedWorkflowExecutionsRequest{Namespace: ns})
			return err
		}), codes.InvalidArgument, "Cluster is not configured for visibility archival."},
		{"ListArchivedWorkflowExecutions page size", call(func() error {
			_, err := ws.ListArchivedWorkflowExecutions(ctx, &workflowservice.ListArchivedWorkflowExecutionsRequest{Namespace: ns, PageSize: 10001})
			return err
		}), codes.InvalidArgument, "PageSize is larger than allowed 10000."},
		{"an unknown namespace first", call(func() error {
			_, err := ws.ListWorkflowRules(ctx, &workflowservice.ListWorkflowRulesRequest{Namespace: "elsewhere"})
			return err
		}), codes.NotFound, "Namespace elsewhere is not found."},
	}
	for _, c := range cases {
		st := serviceerror.ToStatus(c.call())
		if st.Code() != c.code || st.Message() != c.msg {
			t.Errorf("%s: %v %q, want %v %q", c.name, st.Code(), st.Message(), c.code, c.msg)
		}
	}
}
