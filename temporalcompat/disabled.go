package temporalcompat

import (
	"context"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
)

// RPCs that a Temporal server v1.28.1 with its default dynamic config
// refuses: deprecated APIs, and features behind flags that are off by
// default (frontend.workerVersioningDataAPIs, frontend.workerVersioningRuleAPIs,
// frontend.workflowRulesAPIsEnabled, frontend.WorkerHeartbeatsEnabled,
// frontend.ListWorkersEnabled) or need a cluster archival config. Each
// answers as the server's handler does, after the namespace check its
// interceptor makes first.

const msgDeploymentsDeprecated = "Deployments are deprecated and no longer supported, use Worker Deployments instead"

// visibilityArchivalQueryMaxPageSize is the server's
// frontend.visibilityArchivalQueryMaxPageSize.
const visibilityArchivalQueryMaxPageSize = 10000

func errVersioningV1Disabled() error {
	return serviceerror.NewPermissionDenied("Worker versioning v0.1 (Version Set-based, deprecated) is disabled on this namespace.", "")
}

func errVersioningV2Disabled() error {
	return serviceerror.NewPermissionDenied("Worker versioning v0.2 (Rules-based, deprecated) is disabled on this namespace.", "")
}

func errNotSupported(method string) error {
	return serviceerror.NewUnimplemented("method " + method + " not supported")
}

// refuse answers err once the request's namespace is this frontend's.
func (f *Frontend) refuse(namespace string, err error) error {
	if nerr := f.checkNamespace(namespace); nerr != nil {
		return nerr
	}
	return err
}

func (s *service) DescribeDeployment(_ context.Context, req *workflowservice.DescribeDeploymentRequest) (*workflowservice.DescribeDeploymentResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), serviceerror.NewUnimplemented(msgDeploymentsDeprecated))
}

func (s *service) ListDeployments(_ context.Context, req *workflowservice.ListDeploymentsRequest) (*workflowservice.ListDeploymentsResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), serviceerror.NewUnimplemented(msgDeploymentsDeprecated))
}

func (s *service) GetCurrentDeployment(_ context.Context, req *workflowservice.GetCurrentDeploymentRequest) (*workflowservice.GetCurrentDeploymentResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), serviceerror.NewUnimplemented(msgDeploymentsDeprecated))
}

func (s *service) SetCurrentDeployment(_ context.Context, req *workflowservice.SetCurrentDeploymentRequest) (*workflowservice.SetCurrentDeploymentResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), serviceerror.NewUnimplemented(msgDeploymentsDeprecated))
}

func (s *service) GetDeploymentReachability(_ context.Context, req *workflowservice.GetDeploymentReachabilityRequest) (*workflowservice.GetDeploymentReachabilityResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), serviceerror.NewUnimplemented(msgDeploymentsDeprecated))
}

func (s *service) GetWorkerBuildIdCompatibility(_ context.Context, req *workflowservice.GetWorkerBuildIdCompatibilityRequest) (*workflowservice.GetWorkerBuildIdCompatibilityResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errVersioningV1Disabled())
}

func (s *service) UpdateWorkerBuildIdCompatibility(_ context.Context, req *workflowservice.UpdateWorkerBuildIdCompatibilityRequest) (*workflowservice.UpdateWorkerBuildIdCompatibilityResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errVersioningV1Disabled())
}

// GetWorkerTaskReachability is behind the version-set flag but answers
// with the rules-based text, as the server's handler does.
func (s *service) GetWorkerTaskReachability(_ context.Context, req *workflowservice.GetWorkerTaskReachabilityRequest) (*workflowservice.GetWorkerTaskReachabilityResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errVersioningV2Disabled())
}

func (s *service) GetWorkerVersioningRules(_ context.Context, req *workflowservice.GetWorkerVersioningRulesRequest) (*workflowservice.GetWorkerVersioningRulesResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errVersioningV2Disabled())
}

func (s *service) UpdateWorkerVersioningRules(_ context.Context, req *workflowservice.UpdateWorkerVersioningRulesRequest) (*workflowservice.UpdateWorkerVersioningRulesResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errVersioningV2Disabled())
}

func (s *service) CreateWorkflowRule(_ context.Context, req *workflowservice.CreateWorkflowRuleRequest) (*workflowservice.CreateWorkflowRuleResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("CreateWorkflowRule"))
}

func (s *service) DescribeWorkflowRule(_ context.Context, req *workflowservice.DescribeWorkflowRuleRequest) (*workflowservice.DescribeWorkflowRuleResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("DescribeWorkflowRule"))
}

func (s *service) DeleteWorkflowRule(_ context.Context, req *workflowservice.DeleteWorkflowRuleRequest) (*workflowservice.DeleteWorkflowRuleResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("DeleteWorkflowRule"))
}

func (s *service) ListWorkflowRules(_ context.Context, req *workflowservice.ListWorkflowRulesRequest) (*workflowservice.ListWorkflowRulesResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("ListWorkflowRules"))
}

// RecordWorkerHeartbeat and ListWorkers are refused even with their flags
// on in server v1.28.1. The SDK heartbeats only when DescribeNamespace
// advertises the WorkerHeartbeats capability, which this frontend does not.
func (s *service) RecordWorkerHeartbeat(_ context.Context, req *workflowservice.RecordWorkerHeartbeatRequest) (*workflowservice.RecordWorkerHeartbeatResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("RecordWorkerHeartbeat"))
}

func (s *service) ListWorkers(_ context.Context, req *workflowservice.ListWorkersRequest) (*workflowservice.ListWorkersResponse, error) {
	return nil, s.f.refuse(req.GetNamespace(), errNotSupported("ListWorkers"))
}

// ListArchivedWorkflowExecutions: romancy keeps no archive, as a cluster
// without a visibility archival config.
func (s *service) ListArchivedWorkflowExecutions(_ context.Context, req *workflowservice.ListArchivedWorkflowExecutionsRequest) (*workflowservice.ListArchivedWorkflowExecutionsResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	if req.GetPageSize() > visibilityArchivalQueryMaxPageSize {
		return nil, errInvalid("PageSize is larger than allowed %d.", visibilityArchivalQueryMaxPageSize)
	}
	return nil, serviceerror.NewInvalidArgument("Cluster is not configured for visibility archival.")
}
