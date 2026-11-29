package temporalcompat

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Requests are checked as a Temporal server's frontend (v1.28) checks
// them, in its order and with its messages: a request the server refuses
// gets the same refusal here. Where the server fills something in while it
// checks (a request ID, a task queue's kind, a duration over 100 years cut
// to 100 years), so do these checks.

// maxIDLength is the server's default limit.maxIDLength: the longest
// workflow ID, type name, task queue name, request ID or signal name.
const maxIDLength = 1000

// maxDuration is the longest duration the server keeps.
const maxDuration = 100 * 365 * 24 * time.Hour

// reservedTaskQueuePrefix starts the names of the server's own task queues.
const reservedTaskQueuePrefix = "/_sys/"

func validateExecution(exec *commonpb.WorkflowExecution) error {
	switch {
	case exec == nil:
		return serviceerror.NewInvalidArgument("Execution is not set on request.")
	case exec.GetWorkflowId() == "":
		return serviceerror.NewInvalidArgument("WorkflowId is not set on request.")
	}
	if run := exec.GetRunId(); run != "" {
		if _, err := uuid.Parse(run); err != nil {
			return serviceerror.NewInvalidArgument("Invalid RunId.")
		}
	}
	return nil
}

func validateWorkflowID(id string) error {
	switch {
	case id == "":
		return serviceerror.NewInvalidArgument("WorkflowId is not set on request.")
	case len(id) > maxIDLength:
		return serviceerror.NewInvalidArgument("WorkflowId length exceeds limit.")
	}
	return nil
}

func validateWorkflowType(t *commonpb.WorkflowType) error {
	switch {
	case t.GetName() == "":
		return serviceerror.NewInvalidArgument("WorkflowType is not set on request.")
	case len(t.GetName()) > maxIDLength:
		return serviceerror.NewInvalidArgument("WorkflowType length exceeds limit.")
	}
	return nil
}

func validateSignalName(name string) error {
	switch {
	case name == "":
		return serviceerror.NewInvalidArgument("SignalName is not set on request.")
	case len(name) > maxIDLength:
		return serviceerror.NewInvalidArgument("SignalName length exceeds limit.")
	}
	return nil
}

// validateTaskQueue is the server's tqid.NormalizeAndValidate: it also
// sets an unspecified kind to NORMAL.
func validateTaskQueue(tq *taskqueuepb.TaskQueue) error {
	return validatePartition(tq, true)
}

// validatePartition is validateTaskQueue when root is set, and the
// server's tqid.NormalizeAndValidatePartition when not: the name may then
// be a partition's (/_sys/<task queue>/<n>).
func validatePartition(tq *taskqueuepb.TaskQueue, root bool) error {
	if tq == nil {
		return serviceerror.NewInvalidArgument("taskQueue is not set")
	}
	if tq.Kind == enumspb.TASK_QUEUE_KIND_UNSPECIFIED {
		tq.Kind = enumspb.TASK_QUEUE_KIND_NORMAL
	}
	if tq.GetName() == "" {
		return serviceerror.NewInvalidArgument("missing task queue name")
	}
	if err := validateTaskQueueName(tq.GetName(), root); err != nil {
		return err
	}
	if tq.GetKind() == enumspb.TASK_QUEUE_KIND_STICKY && tq.GetNormalName() != "" {
		return validateTaskQueueName(tq.GetNormalName(), false)
	}
	return nil
}

// partitionOf is the server's tqid parseRpcName: the task queue a
// partition's name belongs to, and the partition's number (0 for the
// root partition, whose name is the task queue's).
func partitionOf(name string) (string, int, error) {
	base, n := name, 0
	if strings.HasPrefix(name, reservedTaskQueuePrefix) {
		off := strings.LastIndex(name, "/")
		if off <= len(reservedTaskQueuePrefix) {
			return "", 0, serviceerror.NewInvalidArgument("invalid task queue partition name " + name)
		}
		base = name[len(reservedTaskQueuePrefix):off]
		var err error
		if n, err = strconv.Atoi(name[off+1:]); err != nil || n <= 0 {
			return "", 0, serviceerror.NewInvalidArgument("invalid task queue partition name " + name)
		}
	}
	if strings.HasPrefix(base, reservedTaskQueuePrefix) {
		return "", 0, serviceerror.NewInvalidArgument("task queue family name cannot have prefix /_sys/ " + base)
	}
	return base, n, nil
}

func validateTaskQueueName(name string, root bool) error {
	switch {
	case name == "":
		return serviceerror.NewInvalidArgument("taskQueue is not set")
	case len(name) > maxIDLength:
		return serviceerror.NewInvalidArgument("taskQueue length exceeds limit")
	case root && strings.HasPrefix(name, reservedTaskQueuePrefix):
		return serviceerror.NewInvalidArgumentf("task queue name cannot start with reserved prefix %v", reservedTaskQueuePrefix)
	}
	return nil
}

// validateRequestID gives a request without an ID a new one, as the
// server does: two such starts are two requests, not one sent twice.
func validateRequestID(id *string) error {
	if *id == "" {
		*id = uuid.NewString()
	}
	if len(*id) > maxIDLength {
		return serviceerror.NewInvalidArgument("RequestId length exceeds limit.")
	}
	return nil
}

// checkDuration is the server's timestamp.ValidateAndCapProtoDuration.
func checkDuration(d *durationpb.Duration) error {
	if d == nil {
		return nil
	}
	if (d.GetSeconds() > 0 && d.GetNanos() < 0) || (d.GetSeconds() < 0 && d.GetNanos() > 0) {
		return errors.New("duration has seconds and nanos with different signs")
	}
	if d.AsDuration() < 0 {
		return errors.New("negative duration")
	}
	if d.AsDuration() > maxDuration {
		d.Seconds, d.Nanos = int64(maxDuration/time.Second), 0
	}
	return nil
}

// invalidDuration is the server's error for a duration field it refuses:
// the field's InvalidArgument, wrapped with the cause.
func invalidDuration(field string, cause error) error {
	return fmt.Errorf("%w cause: %v", serviceerror.NewInvalidArgumentf("An invalid %s is set on request.", field), cause)
}

func validateWorkflowTimeouts(exec, run, task *durationpb.Duration) error {
	if err := checkDuration(exec); err != nil {
		return invalidDuration("WorkflowExecutionTimeoutSeconds", err)
	}
	if err := checkDuration(run); err != nil {
		return invalidDuration("WorkflowRunTimeoutSeconds", err)
	}
	if err := checkDuration(task); err != nil {
		return invalidDuration("WorkflowTaskTimeoutSeconds", err)
	}
	return nil
}

func validateStartDelay(cronSchedule string, delay *durationpb.Duration) error {
	if cronSchedule != "" && delay != nil {
		return serviceerror.NewInvalidArgument("CronSchedule and WorkflowStartDelay may not be used together.")
	}
	if err := checkDuration(delay); err != nil {
		return invalidDuration("WorkflowStartDelaySeconds", err)
	}
	return nil
}

// validateCron is the server's backoff.ValidateSchedule.
func validateCron(schedule string) error {
	if schedule == "" {
		return nil
	}
	s, err := cron.ParseStandard(schedule)
	if err != nil {
		return serviceerror.NewInvalidArgument("invalid CronSchedule.")
	}
	if s.Next(time.Now().UTC()).IsZero() {
		return serviceerror.NewInvalidArgument("invalid CronSchedule, no time can be found to satisfy the schedule")
	}
	return nil
}

// validateRetryPolicy checks a workflow's retry policy with the server's
// defaults filled in (retrypolicy.EnsureDefaults, then Validate). The
// request keeps its policy: the start fills it in the same way
// (withRetryDefaults).
func validateRetryPolicy(p *commonpb.RetryPolicy) error {
	if p == nil {
		return nil
	}
	p = proto.Clone(p).(*commonpb.RetryPolicy)
	if p.GetInitialInterval().AsDuration() == 0 {
		p.InitialInterval = durationpb.New(time.Second)
	}
	if p.GetMaximumInterval().AsDuration() == 0 {
		p.MaximumInterval = durationpb.New(100 * p.GetInitialInterval().AsDuration())
	}
	if p.GetBackoffCoefficient() == 0 {
		p.BackoffCoefficient = 2
	}
	if p.GetMaximumAttempts() == 1 {
		return nil // no retries: the rest does not matter
	}
	if err := checkDuration(p.GetInitialInterval()); err != nil {
		return serviceerror.NewInvalidArgumentf("invalid InitialInterval set on retry policy: %v", err)
	}
	if p.GetBackoffCoefficient() < 1 {
		return serviceerror.NewInvalidArgument("BackoffCoefficient cannot be less than 1 on retry policy.")
	}
	if err := checkDuration(p.GetMaximumInterval()); err != nil {
		return serviceerror.NewInvalidArgumentf("invalid MaximumInterval set on retry policy: %v", err)
	}
	if maxInterval := p.GetMaximumInterval().AsDuration(); maxInterval > 0 && maxInterval < p.GetInitialInterval().AsDuration() {
		return serviceerror.NewInvalidArgument("MaximumInterval cannot be less than InitialInterval on retry policy.")
	}
	if p.GetMaximumAttempts() < 0 {
		return serviceerror.NewInvalidArgument("MaximumAttempts cannot be negative on retry policy.")
	}
	for _, t := range p.GetNonRetryableErrorTypes() {
		if v, ok := strings.CutPrefix(t, "TemporalTimeout:"); ok {
			if tt, err := enumspb.TimeoutTypeFromString(v); err != nil || tt == enumspb.TIMEOUT_TYPE_UNSPECIFIED {
				return serviceerror.NewInvalidArgumentf("Invalid timeout type value: %v.", v)
			}
		}
	}
	return nil
}

func validateReusePolicy(reuse enumspb.WorkflowIdReusePolicy, conflict enumspb.WorkflowIdConflictPolicy) error {
	switch {
	case conflict != enumspb.WORKFLOW_ID_CONFLICT_POLICY_UNSPECIFIED && reuse == enumspb.WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING: //nolint:staticcheck // deprecated, still sent by older clients
		return serviceerror.NewInvalidArgument("Invalid WorkflowIDReusePolicy: WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING cannot be used together with a WorkflowIDConflictPolicy")
	case conflict == enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING && reuse == enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE:
		return serviceerror.NewInvalidArgument("Invalid WorkflowIDReusePolicy: WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE cannot be used together with WorkflowIdConflictPolicy WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING")
	}
	return nil
}

func validateOnConflictOptions(o *workflowpb.OnConflictOptions) error {
	if o.GetAttachCompletionCallbacks() && !o.GetAttachRequestId() {
		return serviceerror.NewInvalidArgument("attaching request ID is required for attaching completion callbacks")
	}
	return nil
}

// validateStart is the server's prepareStartWorkflowRequest.
func validateStart(req *workflowservice.StartWorkflowExecutionRequest) error {
	checks := []func() error{
		func() error { return validateWorkflowID(req.GetWorkflowId()) },
		func() error { return validateRetryPolicy(req.GetRetryPolicy()) },
		func() error { return validateStartDelay(req.GetCronSchedule(), req.GetWorkflowStartDelay()) },
		func() error { return validateCron(req.GetCronSchedule()) },
		func() error { return validateWorkflowType(req.GetWorkflowType()) },
		func() error { return validateTaskQueue(req.GetTaskQueue()) },
		func() error {
			return validateWorkflowTimeouts(req.GetWorkflowExecutionTimeout(), req.GetWorkflowRunTimeout(), req.GetWorkflowTaskTimeout())
		},
		func() error { return validateRequestID(&req.RequestId) },
		func() error {
			return validateReusePolicy(req.GetWorkflowIdReusePolicy(), req.GetWorkflowIdConflictPolicy())
		},
		func() error { return validateOnConflictOptions(req.GetOnConflictOptions()) },
	}
	return firstError(checks)
}

// validateSignalWithStart is the server's check of a signal-with-start,
// which takes every conflict policy but FAIL.
func validateSignalWithStart(req *workflowservice.SignalWithStartWorkflowExecutionRequest) error {
	checks := []func() error{
		func() error { return validateWorkflowID(req.GetWorkflowId()) },
		func() error { return validateSignalName(req.GetSignalName()) },
		func() error { return validateWorkflowType(req.GetWorkflowType()) },
		func() error { return validateTaskQueue(req.GetTaskQueue()) },
		func() error { return validateRequestID(&req.RequestId) },
		func() error {
			return validateWorkflowTimeouts(req.GetWorkflowExecutionTimeout(), req.GetWorkflowRunTimeout(), req.GetWorkflowTaskTimeout())
		},
		func() error { return validateRetryPolicy(req.GetRetryPolicy()) },
		func() error { return validateStartDelay(req.GetCronSchedule(), req.GetWorkflowStartDelay()) },
		func() error {
			return validateReusePolicy(req.GetWorkflowIdReusePolicy(), req.GetWorkflowIdConflictPolicy())
		},
		func() error {
			if p := req.GetWorkflowIdConflictPolicy(); p == enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL {
				return serviceerror.NewInvalidArgumentf("Invalid WorkflowIDConflictPolicy: %v is not supported for this operation.", enumspb.WorkflowIdConflictPolicy_name[int32(p)])
			}
			return nil
		},
		func() error { return validateCron(req.GetCronSchedule()) },
	}
	return firstError(checks)
}

func firstError(checks []func() error) error {
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}
