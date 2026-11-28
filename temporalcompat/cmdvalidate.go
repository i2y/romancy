package temporalcompat

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Validation and normalization of workflow task commands, ported from the
// Temporal server's command_attr_validator.go and the mutable-state checks
// whose errors are part of the server's visible behavior.

// validateCommandAttr is the server's failWorkflowTaskOnInvalidArgument:
// only an error whose dynamic type is *serviceerror.InvalidArgument fails
// the workflow task. A fmt.Errorf-wrapped error is returned from the
// server's command handling as it is, so nothing is recorded here either,
// and the worker hears it as the server answers it (serverAnswer).
func validateCommandAttr(cause enumspb.WorkflowTaskFailedCause, err error) error {
	if err == nil {
		return nil
	}
	if invalid, ok := err.(*serviceerror.InvalidArgument); ok {
		return &badCommand{cause: cause, msg: invalid.Error()}
	}
	return &badCommand{drop: true, msg: err.Error(), answer: serverAnswer(err)}
}

// mutableStateCallerError is the server's MutableStateImpl.createCallerError
// with its mutableStateInvalidHistoryActionMsgTemplate. The action strings
// are the server's common/log/tag values.
func mutableStateCallerError(action, details string) error {
	return serviceerror.NewInvalidArgument(fmt.Sprintf("invalid history builder state for action: %v, %v", action, details))
}

const (
	actionActivityTaskScheduled       = "add-activitytask-scheduled-event"
	actionActivityTaskCancelRequested = "add-activitytask-cancel-requested-event"
	actionTimerStarted                = "add-timer-started-event"
	actionTimerCanceled               = "add-timer-canceled-event"
)

// normalizeAndValidateTaskQueue is the server's tqid.NormalizeAndValidate:
// it fills in the kind and default name before validating the name.
func normalizeAndValidateTaskQueue(tq *taskqueuepb.TaskQueue, defaultName string) error {
	if tq == nil {
		return serviceerror.NewInvalidArgument("taskQueue is not set")
	}
	if tq.Kind == enumspb.TASK_QUEUE_KIND_UNSPECIFIED {
		tq.Kind = enumspb.TASK_QUEUE_KIND_NORMAL
	}
	if tq.GetName() == "" {
		if defaultName == "" {
			return serviceerror.NewInvalidArgument("missing task queue name")
		}
		tq.Name = defaultName
	}
	if err := validateTaskQueueName(tq.GetName(), true); err != nil {
		return err
	}
	if tq.GetKind() == enumspb.TASK_QUEUE_KIND_STICKY && tq.GetNormalName() != "" {
		return validateTaskQueueName(tq.GetNormalName(), false)
	}
	return nil
}

// ensureRetryDefaults is the server's retrypolicy.EnsureDefaults with the
// default DefaultRetrySettings (1s, coefficient 2, 100x initial, 0 attempts).
func ensureRetryDefaults(p *commonpb.RetryPolicy) {
	if p.GetMaximumAttempts() == 0 {
		p.MaximumAttempts = 0
	}
	if p.GetInitialInterval().AsDuration() == 0 {
		p.InitialInterval = durationpb.New(time.Second)
	}
	if p.GetMaximumInterval().AsDuration() == 0 {
		p.MaximumInterval = durationpb.New(100 * p.GetInitialInterval().AsDuration())
	}
	if p.GetBackoffCoefficient() == 0 {
		p.BackoffCoefficient = 2
	}
}

// validateRetryPolicyNorm is the server's retrypolicy.Validate. Unlike
// validateRetryPolicy in validate.go it validates the policy after the
// server's defaults were written into it, so its duration caps mutate the
// command's policy too.
func validateRetryPolicyNorm(p *commonpb.RetryPolicy) error {
	if p == nil || p.GetMaximumAttempts() == 1 {
		return nil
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
	for _, nrt := range p.GetNonRetryableErrorTypes() {
		if v, ok := strings.CutPrefix(nrt, "TemporalTimeout:"); ok {
			if tt, err := enumspb.TimeoutTypeFromString(v); err != nil || tt == enumspb.TIMEOUT_TYPE_UNSPECIFIED {
				return serviceerror.NewInvalidArgumentf("Invalid timeout type value: %v.", v)
			}
		}
	}
	return nil
}

// validateActivityRetryPolicy is the server's validateActivityRetryPolicy.
func validateActivityRetryPolicy(p *commonpb.RetryPolicy) error {
	if p == nil {
		return nil
	}
	ensureRetryDefaults(p)
	return validateRetryPolicyNorm(p)
}

// validateWorkflowRetryPolicy is the server's validateWorkflowRetryPolicy:
// nil means no retries, while an explicit policy gets the server's defaults.
func validateWorkflowRetryPolicy(p *commonpb.RetryPolicy) error {
	if p == nil {
		return nil
	}
	ensureRetryDefaults(p)
	return validateRetryPolicyNorm(p)
}

func minDurationPtr(a, b *durationpb.Duration) *durationpb.Duration {
	return durationpb.New(min(a.AsDuration(), b.AsDuration()))
}

// validateActivityScheduleAttributes is the server's
// ValidateActivityScheduleAttributes, including its normalization of the
// four activity timeouts and its default retry policy. Build-ID validation
// and eager execution are outside it in the server's handler and are not
// ported here.
func validateActivityScheduleAttributes(a *commandpb.ScheduleActivityTaskCommandAttributes, runTimeout *durationpb.Duration) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("ScheduleActivityTaskCommandAttributes is not set on ScheduleActivityTaskCommand.")
	}
	if runTimeout == nil {
		runTimeout = durationpb.New(0)
	}
	activityID := a.GetActivityId()
	activityType := a.GetActivityType().GetName()
	if err := normalizeAndValidateTaskQueue(a.TaskQueue, ""); err != nil {
		return fmt.Errorf("invalid TaskQueue on ScheduleActivityTaskCommand: %w. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}
	if activityID == "" {
		return serviceerror.NewInvalidArgumentf("ActivityId is not set on ScheduleActivityTaskCommand. ActivityType=%s", activityType)
	}
	if activityType == "" {
		return serviceerror.NewInvalidArgumentf("ActivityType is not set on ScheduleActivityTaskCommand. ActivityID=%s", activityID)
	}
	if a.RetryPolicy == nil {
		a.RetryPolicy = &commonpb.RetryPolicy{}
	}
	if err := validateActivityRetryPolicy(a.RetryPolicy); err != nil {
		return fmt.Errorf("invalid ActivityRetryPolicy on SechduleActivityTaskCommand: %w. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}
	if len(activityID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("ActivityId on ScheduleActivityTaskCommand exceeds length limit. ActivityId=%s ActivityType=%s Length=%d Limit=%d", activityID, activityType, len(activityID), maxIDLength)
	}
	if len(activityType) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("ActivityType on ScheduleActivityTaskCommand exceeds length limit. ActivityId=%s ActivityType=%s Length=%d Limit=%d", activityID, activityType, len(activityType), maxIDLength)
	}
	if err := checkDuration(a.GetScheduleToCloseTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid ScheduleToCloseTimeout for ScheduleActivityTaskCommand: %v. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}
	if err := checkDuration(a.GetScheduleToStartTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid ScheduleToStartTimeout for ScheduleActivityTaskCommand: %v. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}
	if err := checkDuration(a.GetStartToCloseTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid StartToCloseTimeout for ScheduleActivityTaskCommand: %v. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}
	if err := checkDuration(a.GetHeartbeatTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid HeartbeatTimeout for ScheduleActivityTaskCommand: %v. ActivityId=%s ActivityType=%s", err, activityID, activityType)
	}

	scheduleToCloseSet := a.GetScheduleToCloseTimeout().AsDuration() > 0
	scheduleToStartSet := a.GetScheduleToStartTimeout().AsDuration() > 0
	startToCloseSet := a.GetStartToCloseTimeout().AsDuration() > 0
	switch {
	case scheduleToCloseSet:
		if scheduleToStartSet {
			a.ScheduleToStartTimeout = minDurationPtr(a.GetScheduleToStartTimeout(), a.GetScheduleToCloseTimeout())
		} else {
			a.ScheduleToStartTimeout = a.GetScheduleToCloseTimeout()
		}
		if startToCloseSet {
			a.StartToCloseTimeout = minDurationPtr(a.GetStartToCloseTimeout(), a.GetScheduleToCloseTimeout())
		} else {
			a.StartToCloseTimeout = a.GetScheduleToCloseTimeout()
		}
	case startToCloseSet:
		a.ScheduleToCloseTimeout = runTimeout
		if !scheduleToStartSet {
			a.ScheduleToStartTimeout = runTimeout
		}
	default:
		return serviceerror.NewInvalidArgumentf("A valid StartToClose or ScheduleToCloseTimeout is not set on ScheduleActivityTaskCommand. ActivityId=%s ActivityType=%s", activityID, activityType)
	}
	if runTimeout.AsDuration() > 0 {
		run := runTimeout.AsDuration()
		if a.GetScheduleToCloseTimeout().AsDuration() > run {
			a.ScheduleToCloseTimeout = runTimeout
		}
		if a.GetScheduleToStartTimeout().AsDuration() > run {
			a.ScheduleToStartTimeout = runTimeout
		}
		if a.GetStartToCloseTimeout().AsDuration() > run {
			a.StartToCloseTimeout = runTimeout
		}
		if a.GetHeartbeatTimeout().AsDuration() > run {
			a.HeartbeatTimeout = runTimeout
		}
	}
	a.HeartbeatTimeout = minDurationPtr(a.GetHeartbeatTimeout(), a.GetStartToCloseTimeout())
	return nil
}

// validateTimerScheduleAttributes is the server's ValidateTimerScheduleAttributes.
func validateTimerScheduleAttributes(a *commandpb.StartTimerCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("StartTimerCommandAttributes is not set on StartTimerCommand.")
	}
	timerID := a.GetTimerId()
	if timerID == "" {
		return serviceerror.NewInvalidArgument("TimerId is not set on StartTimerCommand.")
	}
	if len(timerID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("TimerId on StartTimerCommand exceeds length limit. TimerId=%s Length=%d Limit=%d", timerID, len(timerID), maxIDLength)
	}
	if err := checkDuration(a.GetStartToFireTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("An invalid StartToFireTimeout is set on StartTimerCommand: %v. TimerId=%s", err, timerID)
	}
	return nil
}

// validateActivityCancelAttributes is the server's ValidateActivityCancelAttributes.
func validateActivityCancelAttributes(a *commandpb.RequestCancelActivityTaskCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("RequestCancelActivityTaskCommandAttributes is not set on RequestCancelActivityTaskCommand.")
	}
	if a.GetScheduledEventId() <= 0 {
		return serviceerror.NewInvalidArgument("ScheduledEventId is not set on RequestCancelActivityTaskCommand.")
	}
	return nil
}

// validateTimerCancelAttributes is the server's ValidateTimerCancelAttributes.
func validateTimerCancelAttributes(a *commandpb.CancelTimerCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("CancelTimerCommandAttributes is not set on CancelTimerCommand.")
	}
	timerID := a.GetTimerId()
	if timerID == "" {
		return serviceerror.NewInvalidArgument("TimerId is not set on CancelTimerCommand.")
	}
	if len(timerID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("TimerId on CancelTimerCommand exceeds length limit. TimerId=%s Length=%d Limit=%d", timerID, len(timerID), maxIDLength)
	}
	return nil
}

// validateRecordMarkerAttributes is the server's ValidateRecordMarkerAttributes.
func validateRecordMarkerAttributes(a *commandpb.RecordMarkerCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("RecordMarkerCommandAttributes is not set on RecordMarkerCommand.")
	}
	markerName := a.GetMarkerName()
	if markerName == "" {
		return serviceerror.NewInvalidArgument("MarkerName is not set on RecordMarkerCommand.")
	}
	if len(markerName) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("MarkerName on RecordMarkerCommand exceeds length limit. MarkerName=%s Length=%d Limit=%d", markerName, len(markerName), maxIDLength)
	}
	return nil
}

// validateCompleteWorkflowExecutionAttributes is the server's
// ValidateCompleteWorkflowExecutionAttributes.
func validateCompleteWorkflowExecutionAttributes(a *commandpb.CompleteWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("CompleteWorkflowExecutionCommandAttributes is not set on CompleteWorkflowExecutionCommand.")
	}
	return nil
}

// validateFailWorkflowExecutionAttributes is the server's
// ValidateFailWorkflowExecutionAttributes.
func validateFailWorkflowExecutionAttributes(a *commandpb.FailWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("FailWorkflowExecutionCommandAttributes is not set on FailWorkflowExecutionCommand.")
	}
	if a.GetFailure() == nil {
		return serviceerror.NewInvalidArgument("Failure is not set on FailWorkflowExecutionCommand.")
	}
	return nil
}

// validateCancelWorkflowExecutionAttributes is the server's
// ValidateCancelWorkflowExecutionAttributes.
func validateCancelWorkflowExecutionAttributes(a *commandpb.CancelWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("CancelWorkflowExecutionCommandAttributes is not set on CancelWorkflowExecutionCommand.")
	}
	return nil
}

func validCommandRunID(id string) bool {
	if id == "" {
		return true
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// validateCancelExternalWorkflowExecutionAttributes is the server's
// ValidateCancelExternalWorkflowExecutionAttributes. The cross-namespace
// check is necessarily satisfied here because the namespace lookup accepts
// only this frontend's one namespace.
func validateCancelExternalWorkflowExecutionAttributes(initiated map[string]struct{}, a *commandpb.RequestCancelExternalWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("RequestCancelExternalWorkflowExecutionCommandAttributes is not set on RequestCancelExternalWorkflowExecutionCommand.")
	}
	workflowID := a.GetWorkflowId()
	ns := a.GetNamespace() //nolint:staticcheck // the SDK still sends the namespace
	runID := a.GetRunId()
	if workflowID == "" {
		return serviceerror.NewInvalidArgumentf("WorkflowId is not set on RequestCancelExternalWorkflowExecutionCommand. Namespace=%s RunId=%s", ns, runID)
	}
	if len(ns) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("Namespace on RequestCancelExternalWorkflowExecutionCommand exceeds length limit. WorkflowId=%s RunId=%s Namespace=%s Length=%d Limit=%d", workflowID, runID, ns, len(ns), maxIDLength)
	}
	if len(workflowID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("WorkflowId on RequestCancelExternalWorkflowExecutionCommand exceeds length limit. WorkflowId=%s Length=%d Limit=%d RunId=%s Namespace=%s", workflowID, len(workflowID), maxIDLength, runID, ns)
	}
	if !validCommandRunID(runID) {
		return serviceerror.NewInvalidArgumentf("Invalid RunId set on RequestCancelExternalWorkflowExecutionCommand. WorkflowId=%s RunId=%s Namespace=%s", workflowID, runID, ns)
	}
	if _, ok := initiated[workflowID]; ok {
		return serviceerror.NewInvalidArgumentf("Start and RequestCancel for child workflow is not allowed in same workflow task. WorkflowId=%s RunId=%s Namespace=%s", workflowID, runID, ns)
	}
	return nil
}

// validateSignalExternalWorkflowExecutionAttributes is the server's
// ValidateSignalExternalWorkflowExecutionAttributes.
func validateSignalExternalWorkflowExecutionAttributes(a *commandpb.SignalExternalWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("SignalExternalWorkflowExecutionCommandAttributes is not set on SignalExternalWorkflowExecutionCommand.")
	}
	if a.Execution == nil {
		return serviceerror.NewInvalidArgument("Execution is not set on SignalExternalWorkflowExecutionCommand.")
	}
	workflowID := a.Execution.GetWorkflowId()
	ns := a.GetNamespace() //nolint:staticcheck // the SDK still sends the namespace
	runID := a.Execution.GetRunId()
	signalName := a.GetSignalName()
	if workflowID == "" {
		return serviceerror.NewInvalidArgumentf("WorkflowId is not set on SignalExternalWorkflowExecutionCommand. Namespace=%s RunId=%s SignalName=%s", ns, runID, signalName)
	}
	if len(ns) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("Namespace on SignalExternalWorkflowExecutionCommand exceeds length limit. WorkflowId=%s Namespace=%s Length=%d Limit=%d RunId=%s SignalName=%s", workflowID, ns, len(ns), maxIDLength, runID, signalName)
	}
	if len(workflowID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("WorkflowId on SignalExternalWorkflowExecutionCommand exceeds length limit. WorkflowId=%s Length=%d Limit=%d Namespace=%s RunId=%s SignalName=%s", workflowID, len(workflowID), maxIDLength, ns, runID, signalName)
	}
	if !validCommandRunID(runID) {
		return serviceerror.NewInvalidArgumentf("Invalid RunId set on SignalExternalWorkflowExecutionCommand. WorkflowId=%s Namespace=%s RunId=%s SignalName=%s", workflowID, ns, runID, signalName)
	}
	if signalName == "" {
		return serviceerror.NewInvalidArgumentf("SignalName is not set on SignalExternalWorkflowExecutionCommand. WorkflowId=%s Namespace=%s RunId=%s", workflowID, ns, runID)
	}
	return nil
}

// unaliasCommandSearchAttributes is the UnaliasFields call the server's
// handler makes for the search attributes of an upsert, a continue-as-new or
// a child before it validates the command: a name with no mapping fails the
// task with BAD_SEARCH_ATTRIBUTES.
func (r *run) unaliasCommandSearchAttributes(sa **commonpb.SearchAttributes) error {
	out, err := r.f.unaliasSearchAttributes(r.ctx.Context(), *sa)
	if err != nil {
		return validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES, err)
	}
	*sa = out
	return nil
}

// validateCommandSearchAttributes is the searchAttributesValidator.Validate
// that the server's command validators run: names, types and values. The
// handler measures sizes after the validator.
func (r *run) validateCommandSearchAttributes(sa *commonpb.SearchAttributes) error {
	return r.f.validateSearchAttributeValues(r.ctx.Context(), sa)
}

// validateUpsertWorkflowSearchAttributes is the server's
// ValidateUpsertWorkflowSearchAttributes. Its search attribute error is not
// wrapped, so it fails the task.
func (r *run) validateUpsertWorkflowSearchAttributes(a *commandpb.UpsertWorkflowSearchAttributesCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("UpsertWorkflowSearchAttributesCommandAttributes is not set on UpsertWorkflowSearchAttributesCommand.")
	}
	if a.SearchAttributes == nil {
		return serviceerror.NewInvalidArgument("SearchAttributes is not set on UpsertWorkflowSearchAttributesCommand.")
	}
	if len(a.GetSearchAttributes().GetIndexedFields()) == 0 {
		return serviceerror.NewInvalidArgument("IndexedFields is not set on UpsertWorkflowSearchAttributesCommand.")
	}
	return r.validateCommandSearchAttributes(a.GetSearchAttributes())
}

// validateModifyWorkflowProperties is the server's ValidateModifyWorkflowProperties.
func validateModifyWorkflowProperties(a *commandpb.ModifyWorkflowPropertiesCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("ModifyWorkflowPropertiesCommandAttributes is not set on ModifyWorkflowPropertiesCommand.")
	}
	if a.UpsertedMemo == nil {
		return serviceerror.NewInvalidArgument("UpsertedMemo is not set on ModifyWorkflowPropertiesCommand.")
	}
	if len(a.GetUpsertedMemo().GetFields()) == 0 {
		return serviceerror.NewInvalidArgument("UpsertedMemo.Fields is not set on ModifyWorkflowPropertiesCommand.")
	}
	return nil
}

// overrideRunTimeout is the server's overrideWorkflowRunTimeout.
func overrideRunTimeout(run, execution time.Duration) time.Duration {
	if execution == 0 {
		return run
	}
	if run == 0 {
		return execution
	}
	return min(run, execution)
}

// overrideTaskTimeout is the server's overrideWorkflowTaskTimeout with this
// server's default workflow task timeout.
func overrideTaskTimeout(task, run time.Duration) time.Duration {
	if task == 0 {
		task = defaultWorkflowTaskTimeout
	}
	task = min(task, maxWorkflowTaskTimeout)
	if run == 0 {
		return task
	}
	return min(task, run)
}

// validateContinueAsNewWorkflowExecutionAttributes is the server's
// ValidateContinueAsNewWorkflowExecutionAttributes. The current run's
// started attributes are its executionInfo here.
func (r *run) validateContinueAsNewWorkflowExecutionAttributes(a *commandpb.ContinueAsNewWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("ContinueAsNewWorkflowExecutionCommandAttributes is not set on ContinueAsNewWorkflowExecutionCommand.")
	}
	if a.WorkflowType == nil || a.WorkflowType.GetName() == "" {
		a.WorkflowType = &commonpb.WorkflowType{Name: r.attrs.GetWorkflowType().GetName()}
	}
	wfType := a.WorkflowType.GetName()
	if len(wfType) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("WorkflowType on ContinueAsNewWorkflowExecutionCommand exceeds length limit. WorkflowType=%s Length=%d Limit=%d", wfType, len(wfType), maxIDLength)
	}
	if a.TaskQueue == nil {
		a.TaskQueue = &taskqueuepb.TaskQueue{Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
	}
	if err := normalizeAndValidateTaskQueue(a.TaskQueue, r.attrs.GetTaskQueue().GetName()); err != nil {
		return fmt.Errorf("error validating ContinueAsNewWorkflowExecutionCommand TaskQueue: %w. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	if err := checkDuration(a.GetWorkflowRunTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid WorkflowRunTimeout on ContinueAsNewWorkflowExecutionCommand: %v. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	if err := checkDuration(a.GetWorkflowTaskTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid WorkflowTaskTimeout on ContinueAsNewWorkflowExecutionCommand: %v. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	if err := checkDuration(a.GetBackoffStartInterval()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid BackoffStartInterval on ContinueAsNewWorkflowExecutionCommand: %v. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	if a.GetWorkflowRunTimeout().AsDuration() == 0 {
		a.WorkflowRunTimeout = r.attrs.GetWorkflowRunTimeout()
	}
	if a.GetWorkflowTaskTimeout().AsDuration() == 0 {
		a.WorkflowTaskTimeout = r.attrs.GetWorkflowTaskTimeout()
	}
	a.WorkflowRunTimeout = durationpb.New(overrideRunTimeout(a.GetWorkflowRunTimeout().AsDuration(), r.attrs.GetWorkflowExecutionTimeout().AsDuration()))
	a.WorkflowTaskTimeout = durationpb.New(overrideTaskTimeout(a.GetWorkflowTaskTimeout().AsDuration(), a.GetWorkflowRunTimeout().AsDuration()))
	if err := validateWorkflowRetryPolicy(a.RetryPolicy); err != nil {
		return fmt.Errorf("invalid WorkflowRetryPolicy on ContinueAsNewWorkflowExecutionCommand: %w. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	if err := r.validateCommandSearchAttributes(a.GetSearchAttributes()); err != nil {
		return fmt.Errorf("invalid SearchAttributes on ContinueAsNewWorkflowExecutionCommand: %w. WorkflowType=%s TaskQueue=%s", err, wfType, a.TaskQueue)
	}
	return nil
}

// validateStartChildExecutionAttributes is the server's
// ValidateStartChildExecutionAttributes. The namespace lookup and cross
// namespace check are already satisfied by this one-namespace frontend.
func (r *run) validateStartChildExecutionAttributes(a *commandpb.StartChildWorkflowExecutionCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("StartChildWorkflowExecutionCommandAttributes is not set on StartChildWorkflowExecutionCommand.")
	}
	wfID := a.GetWorkflowId()
	wfType := a.GetWorkflowType().GetName()
	ns := a.GetNamespace() //nolint:staticcheck // the SDK still sends the namespace
	if wfID == "" {
		return serviceerror.NewInvalidArgumentf("Required field WorkflowId is not set on StartChildWorkflowExecutionCommand. WorkflowType=%s Namespace=%s", wfType, ns)
	}
	if wfType == "" {
		return serviceerror.NewInvalidArgumentf("Required field WorkflowType is not set on StartChildWorkflowExecutionCommand. WorkflowId=%s Namespace=%s", wfID, ns)
	}
	if len(ns) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("Namespace on StartChildWorkflowExecutionCommand exceeds length limit. WorkflowId=%s WorkflowType=%s Namespace=%s Length=%d Limit=%d", wfID, wfType, ns, len(ns), maxIDLength)
	}
	if len(wfID) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("WorkflowId on StartChildWorkflowExecutionCommand exceeds length limit. WorkflowId=%s Length=%d Limit=%d WorkflowType=%s Namespace=%s", wfID, len(wfID), maxIDLength, wfType, ns)
	}
	if len(wfType) > maxIDLength {
		return serviceerror.NewInvalidArgumentf("WorkflowType on StartChildWorkflowExecutionCommand exceeds length limit. WorkflowId=%s WorkflowType=%s Length=%d Limit=%d Namespace=%s", wfID, wfType, len(wfType), maxIDLength, ns)
	}
	if err := checkDuration(a.GetWorkflowExecutionTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid WorkflowExecutionTimeout on StartChildWorkflowExecutionCommand: %v. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if err := checkDuration(a.GetWorkflowRunTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid WorkflowRunTimeout on StartChildWorkflowExecutionCommand: %v. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if err := checkDuration(a.GetWorkflowTaskTimeout()); err != nil {
		return serviceerror.NewInvalidArgumentf("Invalid WorkflowTaskTimeout on StartChildWorkflowExecutionCommand: %v. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if err := validateWorkflowRetryPolicy(a.RetryPolicy); err != nil {
		return fmt.Errorf("invalid WorkflowRetryPolicy on StartChildWorkflowExecutionCommand: %w. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if err := validateCron(a.GetCronSchedule()); err != nil {
		return fmt.Errorf("invalid CronSchedule on StartChildWorkflowExecutionCommand: %w. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if err := r.validateCommandSearchAttributes(a.GetSearchAttributes()); err != nil {
		return fmt.Errorf("invalid SearchAttributes on StartChildWorkflowCommand: %w. WorkflowId=%s WorkflowType=%s Namespace=%s", err, wfID, wfType, ns)
	}
	if a.TaskQueue == nil {
		a.TaskQueue = &taskqueuepb.TaskQueue{Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
	}
	if err := normalizeAndValidateTaskQueue(a.TaskQueue, r.attrs.GetTaskQueue().GetName()); err != nil {
		return fmt.Errorf("invalid TaskQueue on StartChildWorkflowExecutionCommand: %w. WorkflowId=%s WorkflowType=%s Namespace=%s TaskQueue=%s", err, wfID, wfType, ns, a.TaskQueue)
	}
	a.WorkflowRunTimeout = durationpb.New(overrideRunTimeout(a.GetWorkflowRunTimeout().AsDuration(), a.GetWorkflowExecutionTimeout().AsDuration()))
	a.WorkflowTaskTimeout = durationpb.New(overrideTaskTimeout(a.GetWorkflowTaskTimeout().AsDuration(), a.GetWorkflowRunTimeout().AsDuration()))
	return nil
}

// validateProtocolMessageAttributes is the server's
// ValidateProtocolMessageAttributes.
func validateProtocolMessageAttributes(a *commandpb.ProtocolMessageCommandAttributes) error {
	if a == nil {
		return serviceerror.NewInvalidArgument("ProtocolMessageCommandAttributes is not set on ProtocolMessageCommand.")
	}
	if a.MessageId == "" {
		return serviceerror.NewInvalidArgument("MessageID is not set on ProtocolMessageCommand.")
	}
	return nil
}

// identifyProtocolMessage is the server's protocol.Identify: the protocol
// type is the body's type URL up to its last dot.
func identifyProtocolMessage(m *protocolpb.Message) (protoType, msgType string, err error) {
	if m == nil {
		return "", "", errors.New("nil message")
	}
	if m.GetBody() == nil {
		return "", "", errors.New("nil message body")
	}
	name := string(m.GetBody().MessageName())
	if name == "" {
		return "", "", errors.New("no message name specified")
	}
	dot := strings.LastIndex(name, ".")
	if dot < 0 {
		return "", name, fmt.Errorf("%w: no . found in %q", errors.New("failed to extract protocol type"), name)
	}
	return name[:dot], name, nil
}

// commandValidation is the per-task state the server's mutable state has
// while commands are applied: pending activities and timers, and children
// initiated earlier in the same task. The task's inputs (r.carry) are in its
// history: an activity they end or a timer they fire is no longer pending.
// What arrived while the task ran waits for the next task, as the server
// buffers it: the inbox's messages, and the activity outcomes and timer
// fires in run.held (bufferFull).
// Nothing here changes the run, since a refused task records none of it.
type commandValidation struct {
	r *run

	activityEnds     map[int64]bool
	timerFired       map[string]bool
	activityIDs      map[string]bool
	activityEventIDs map[int64]bool
	activityCancels  map[int64]bool
	timerStarted     map[string]int64
	timerCanceled    map[string]bool
	childInitiated   map[string]struct{}
}

func newCommandValidation(r *run) *commandValidation {
	v := &commandValidation{
		r:            r,
		activityEnds: map[int64]bool{}, timerFired: map[string]bool{},
		activityIDs: map[string]bool{}, activityEventIDs: map[int64]bool{}, activityCancels: map[int64]bool{},
		timerStarted: map[string]int64{}, timerCanceled: map[string]bool{}, childInitiated: map[string]struct{}{},
	}
	for _, e := range r.carry {
		switch e.GetEventType() {
		case enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED,
			enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT, enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCELED:
			v.activityEnds[activityScheduledID(e)] = true
		case enumspb.EVENT_TYPE_TIMER_FIRED:
			v.timerFired[e.GetTimerFiredEventAttributes().GetTimerId()] = true
		}
	}
	return v
}

func (v *commandValidation) activityOpenByID(id string) bool {
	for sched, a := range v.r.acts {
		if !v.activityEnds[sched] && a.attrs.GetActivityId() == id {
			return true
		}
	}
	return v.activityIDs[id]
}

// checkDuplicateActivity is the duplicate-ID part of the server's
// AddActivityTaskScheduledEvent.
func (v *commandValidation) checkDuplicateActivity(id string) error {
	if v.activityOpenByID(id) {
		return validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_SCHEDULE_ACTIVITY_DUPLICATE_ID,
			mutableStateCallerError(actionActivityTaskScheduled, "ActivityID: "+id))
	}
	return nil
}

func (v *commandValidation) noteActivity(id string, eventID int64) {
	v.activityIDs[id] = true
	v.activityEventIDs[eventID] = true
}

func (v *commandValidation) openActivity(scheduled int64) (*actState, bool) {
	if a := v.r.acts[scheduled]; a != nil && !v.activityEnds[scheduled] {
		return a, true
	}
	if v.activityEventIDs[scheduled] {
		return nil, true
	}
	return nil, false
}

// checkActivityCancel is the error part of the server's
// AddActivityTaskCancelRequestedEvent: the activity is pending (or was
// scheduled earlier in this task) and its cancel was not requested yet. An
// activity that ended while the task ran is still pending here; the server
// takes its cancel too (HasActivityFinishEvent of the buffered end).
func (v *commandValidation) checkActivityCancel(scheduled int64) error {
	act, open := v.openActivity(scheduled)
	if !open || (act != nil && act.cancelRequested) || v.activityCancels[scheduled] {
		return validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_REQUEST_CANCEL_ACTIVITY_ATTRIBUTES,
			mutableStateCallerError(actionActivityTaskCancelRequested, fmt.Sprintf("ScheduledEventID: %d", scheduled)))
	}
	return nil
}

func (v *commandValidation) noteActivityCancel(scheduled int64) {
	v.activityCancels[scheduled] = true
}

func (v *commandValidation) timerOpen(id string) bool {
	if v.timerCanceled[id] {
		return false
	}
	if v.timerStarted[id] != 0 {
		return true
	}
	t := v.r.timers[id]
	return t != nil && !t.fired && !v.timerFired[id]
}

// checkDuplicateTimer is the duplicate-ID part of the server's
// AddTimerStartedEvent.
func (v *commandValidation) checkDuplicateTimer(id string) error {
	if v.timerOpen(id) {
		return validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_START_TIMER_DUPLICATE_ID,
			mutableStateCallerError(actionTimerStarted, "TimerID: "+id))
	}
	return nil
}

func (v *commandValidation) noteTimerStarted(id string, eventID int64) {
	v.timerStarted[id] = eventID
	delete(v.timerCanceled, id)
}

// cancelTimerTarget is the server's AddTimerCanceledEvent: the timer is
// pending, or started earlier in this task, and TimerCanceled names its
// started event. A timer whose fire came due while the task ran is pending
// here, fired or not: the server takes its cancel too, removing the
// buffered TimerFired (GetAndRemoveTimerFireEvent), and the recorded
// TimerCanceled removes a fire that waits in run.held (timerEnded). A timer
// this task's history fired is not pending, and its fire cannot be removed:
// the timer is unknown.
func (v *commandValidation) cancelTimerTarget(id string) (int64, error) {
	if !v.timerCanceled[id] {
		if startedID := v.timerStarted[id]; startedID != 0 {
			v.timerCanceled[id] = true
			return startedID, nil
		}
		if t := v.r.timers[id]; t != nil && !v.timerFired[id] {
			v.timerCanceled[id] = true
			return t.startedID, nil
		}
	}
	return 0, validateCommandAttr(enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_CANCEL_TIMER_ATTRIBUTES,
		mutableStateCallerError(actionTimerCanceled, "TimerID: "+id))
}

func (v *commandValidation) noteChild(id string) {
	v.childInitiated[id] = struct{}{}
}

// commandNamespace is the server's namespaceRegistry.GetNamespace before
// external and child command validation: this frontend serves one namespace,
// and any other name is its NamespaceNotFound error, returned without
// failing the workflow task.
func (r *run) commandNamespace(ns string) error {
	if ns == "" || ns == r.ns {
		return nil
	}
	err := serviceerror.NewNamespaceNotFound(ns)
	return &badCommand{drop: true, msg: err.Error(), answer: err}
}
