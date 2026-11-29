package temporalcompat

import (
	commonpb "go.temporal.io/api/common/v1"
	deploymentpb "go.temporal.io/api/deployment/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
)

// The worker versioning fields a Temporal server writes on the events of a
// workflow task, from what the worker sends. This frontend routes no task
// by version (it serves no versioning rules or deployments): it records
// the fields as the server does for a run with no assigned build ID, so
// that a worker that replays the history sees the build IDs it would see
// (the SDK's GetCurrentBuildID reads them from the completed events).

// pollStamp is the worker version a Temporal server writes on the started
// event of a task a poll took (worker_versioning.StampFromCapabilities):
// the poll's build ID and whether it uses versioning; none without a build
// ID, or for a versioned worker of a deployment series.
func pollStamp(c *commonpb.WorkerVersionCapabilities) *commonpb.WorkerVersionStamp {
	if c.GetBuildId() == "" || c.GetUseVersioning() && c.GetDeploymentSeriesName() != "" {
		return nil
	}
	return &commonpb.WorkerVersionStamp{UseVersioning: c.GetUseVersioning(), BuildId: c.GetBuildId()}
}

// inlineStamp is the worker version a Temporal server writes on the
// started event of the task a completion takes at once
// (ReturnNewWorkflowTask): the completion's, unless it uses versioning,
// which the server leaves out for a run with no assigned build ID.
func inlineStamp(c *workflowservice.RespondWorkflowTaskCompletedRequest) *commonpb.WorkerVersionStamp {
	s := c.GetWorkerVersionStamp() //nolint:staticcheck // as the server
	if s.GetUseVersioning() {
		return nil
	}
	return s
}

// completedAttrs is the WorkflowTaskCompleted event of completion c, as a
// Temporal server writes it (workflowTaskStateMachine.
// AddWorkflowTaskCompletedEvent): the deployment name the worker's options
// give, or its deployment's series; the version of a versioned worker's
// options, or its deployment, each only with both a name and a build ID
// (worker_versioning.DeploymentOrVersion); and the versioning behavior,
// unspecified for a worker whose options are not versioned.
func completedAttrs(c *workflowservice.RespondWorkflowTaskCompletedRequest, scheduled, started int64) *historypb.WorkflowTaskCompletedEventAttributes {
	opts, dep := c.GetDeploymentOptions(), c.GetDeployment() //nolint:staticcheck // as the server
	name := opts.GetDeploymentName()
	if name == "" {
		name = dep.GetSeriesName()
	}
	behavior := c.GetVersioningBehavior()
	versioned := opts.GetWorkerVersioningMode() == enumspb.WORKER_VERSIONING_MODE_VERSIONED
	if opts != nil && !versioned {
		behavior = enumspb.VERSIONING_BEHAVIOR_UNSPECIFIED
	}
	series, build := dep.GetSeriesName(), dep.GetBuildId()
	if versioned {
		series, build = opts.GetDeploymentName(), opts.GetBuildId()
	}
	var version *deploymentpb.WorkerDeploymentVersion
	if series != "" && build != "" {
		version = &deploymentpb.WorkerDeploymentVersion{BuildId: build, DeploymentName: series}
	}
	return &historypb.WorkflowTaskCompletedEventAttributes{
		ScheduledEventId: scheduled, StartedEventId: started,
		Identity:             c.GetIdentity(),
		BinaryChecksum:       c.GetBinaryChecksum(),     //nolint:staticcheck // as the server
		WorkerVersion:        c.GetWorkerVersionStamp(), //nolint:staticcheck // as the server
		SdkMetadata:          c.GetSdkMetadata(),
		MeteringMetadata:     c.GetMeteringMetadata(),
		WorkerDeploymentName: name,
		DeploymentVersion:    version,
		VersioningBehavior:   behavior,
	}
}
