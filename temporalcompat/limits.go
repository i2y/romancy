package temporalcompat

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/serviceerror"
	"google.golang.org/protobuf/proto"
)

// The server's failure reasons (common/util.go). They are the messages of
// the server failures that replace or reject oversized activity payloads.
const (
	failureReasonCompleteResultExceedsLimit = "Complete result exceeds size limit."
	failureReasonFailureExceedsLimit        = "Failure exceeds size limit."
	failureReasonCancelDetailsExceedsLimit  = "Cancel details exceed size limit."
	failureReasonHeartbeatExceedsLimit      = "Heartbeat details exceed size limit."
)

// protoSize is the generated message's Size method the server uses: zero
// for nil, otherwise the size of the wire encoding.
func protoSize(m proto.Message) int {
	if m == nil {
		return 0
	}
	v := reflect.ValueOf(m)
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return 0
	}
	return proto.Size(m)
}

// checkBlobSize is the server's common.CheckEventBlobSizeLimit: the error
// limit applies only once the warning limit is exceeded.
func (f *Frontend) checkBlobSize(size, warn, limit int, op, wfID, runID string) error {
	if size > warn {
		f.log.Warn("Blob data size exceeds the warning limit.",
			"namespace", f.opts.Namespace, "workflow_id", wfID, "run_id", runID, "size", size, "operation", op)
		if size > limit {
			return serviceerror.NewInvalidArgument("Blob data size exceeds limit.")
		}
	}
	return nil
}

// retriedFailure is the server's truncateRetryableActivityFailure: the
// failure a retried activity attempt leaves as the activity's last failure
// (the next attempt's started event, the cause of a later timeout, and
// DescribeWorkflowExecution's pending activity). One over the error limit
// becomes a server failure whose cause is the failure truncated to that
// limit. The server logs when it retries the attempt; log is nil where we
// only read what it kept.
func (f *Frontend) retriedFailure(fail *failurepb.Failure, log *slog.Logger) *failurepb.Failure {
	size := protoSize(fail)
	if size <= f.opts.MutableStateActivityFailureSizeLimitWarn {
		return fail
	}
	limit := f.opts.MutableStateActivityFailureSizeLimitError
	if size <= limit {
		if log != nil {
			log.Warn("Activity failure size exceeds warning limit for mutable state.",
				"namespace", f.opts.Namespace, "size", size, "operation", "RetryActivity")
		}
		return fail
	}
	if log != nil {
		log.Warn("Activity failure size exceeds error limit for mutable state, truncated.",
			"namespace", f.opts.Namespace, "size", size, "operation", "RetryActivity")
	}
	// Only retried failures are kept, so the server failure is retryable
	// (the server says the flag is there for debugging only).
	kept := serverFailure(failureReasonFailureExceedsLimit, false)
	kept.Cause = truncateFailure(fail, limit)
	return kept
}

// checkStartSizes is the size part of the server's history
// ValidateStart: input against the blob limits, memo against the memo
// limits, whose error has the memo's own message.
func (f *Frontend) checkStartSizes(input, memo proto.Message, wfID, op string) error {
	if err := f.checkBlobSize(protoSize(input), f.opts.BlobSizeLimitWarn, f.opts.BlobSizeLimitError, op, wfID, ""); err != nil {
		return err
	}
	if err := f.checkBlobSize(protoSize(memo), f.opts.MemoSizeLimitWarn, f.opts.MemoSizeLimitError, op, wfID, ""); err != nil {
		return serviceerror.NewInvalidArgument("Memo size exceeds limit.")
	}
	return nil
}

// tokenWorkflowIDs reads the IDs this frontend puts in its opaque task
// tokens, for the warning log. An alien or malformed token has none.
func tokenWorkflowIDs(token []byte) (wfID, runID string) {
	var ids struct {
		WorkflowID string `json:"wf"`
		RunID      string `json:"run"`
	}
	if err := json.Unmarshal(token, &ids); err != nil {
		return "", ""
	}
	return ids.WorkflowID, ids.RunID
}

// truncateFailure is the server's failure.Truncate.
func truncateFailure(f *failurepb.Failure, maxSize int) *failurepb.Failure {
	return truncateFailureWithDepth(f, maxSize, 20)
}

// truncateFailureWithDepth is the server's failure.TruncateWithDepth.
func truncateFailureWithDepth(f *failurepb.Failure, maxSize, maxDepth int) *failurepb.Failure {
	if f == nil {
		return nil
	}

	// note that bytes are given to earlier calls first, so call in order of importance
	trunc := func(s string) string {
		s = truncateUTF8(s, maxSize)
		maxSize -= len(s)
		if s != "" {
			maxSize -= 4 // account for proto overhead
		}
		return s
	}

	newFailure := &failurepb.Failure{}

	// Keep failure info for ApplicationFailureInfo and for ServerFailureInfo to persist NonRetryable flag.
	if i := f.GetApplicationFailureInfo(); i != nil {
		newFailure.FailureInfo = &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			NonRetryable: i.NonRetryable,
			Type:         trunc(i.Type),
		}}
		maxSize -= 8 // account for proto overhead
	} else if i := f.GetServerFailureInfo(); i != nil {
		newFailure.FailureInfo = &failurepb.Failure_ServerFailureInfo{ServerFailureInfo: &failurepb.ServerFailureInfo{
			NonRetryable: i.NonRetryable,
		}}
		maxSize -= 4 // account for proto overhead
	}

	newFailure.Source = trunc(f.Source)
	newFailure.Message = trunc(f.Message)
	newFailure.StackTrace = trunc(f.StackTrace)
	if f.Cause != nil && maxSize > 4 && maxDepth > 0 {
		newFailure.Cause = truncateFailureWithDepth(f.Cause, maxSize-4, maxDepth-1)
	}

	return newFailure
}

// truncateUTF8 is the server's util.TruncateUTF8.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	} else if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// approximateSchedulePayloadsSize approximates the server's measurement of
// the internal proto (StartScheduleArgs or FullUpdateRequest) it converts
// with PreferProtoDataConverter: one binary/protobuf payload of the wrapped
// schedule, as the task specifies.
func approximateSchedulePayloadsSize(sched *schedulepb.Schedule) (int, error) {
	if sched == nil {
		sched = &schedulepb.Schedule{}
	}
	data, err := proto.Marshal(sched)
	if err != nil {
		return 0, err
	}
	return protoSize(&commonpb.Payloads{Payloads: []*commonpb.Payload{{
		Metadata: map[string][]byte{
			"encoding":    []byte("binary/protobuf"),
			"messageType": []byte("temporal.api.schedule.v1.Schedule"),
		},
		Data: data,
	}}}), nil
}

// The server's limits of a workflow's search attributes
// (frontend.searchAttributesSizeOfValueLimit and
// frontend.searchAttributesTotalSizeLimit).
const (
	searchAttributesNumberOfKeysLimit = 100
	searchAttributeValueLimit         = 2 * 1024
	searchAttributesTotalLimit        = 40 * 1024
)

// validateSearchAttributeSizes is the server's searchattribute
// Validator.ValidateSize. Of several values over the limit it names the
// first in name order; the server takes them in map order.
func validateSearchAttributeSizes(sa *commonpb.SearchAttributes) error {
	if sa == nil {
		return nil
	}
	fields := sa.GetIndexedFields()
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if n := len(fields[name].GetData()); n > searchAttributeValueLimit {
			return serviceerror.NewInvalidArgumentf("search attribute %s value size %d exceeds size limit %d", name, n, searchAttributeValueLimit)
		}
	}
	if n := proto.Size(sa); n > searchAttributesTotalLimit {
		return serviceerror.NewInvalidArgumentf("total size of search attributes %d exceeds size limit %d", n, searchAttributesTotalLimit)
	}
	return nil
}

// The server's descriptions of a workflow's pending work, in the error of
// a command over its limit (workflow_size_checker.go).
const (
	pendingActivitiesDescription = "pending activities"
	pendingChildrenDescription   = "pending child workflow executions"
	pendingCancelsDescription    = "pending requests to cancel external workflows"
	pendingSignalsDescription    = "pending signals to external workflows"
)

// workflowLimits checks the commands of a completed workflow task as a
// Temporal server's workflowSizeChecker does: a payload over a size limit
// terminates the workflow, and a command that adds to pending work at its
// per-workflow limit fails the task. It counts the pending work as the
// server's mutable state holds it while the commands come: what the run has
// open, less what the round records the end of before the task, plus what
// the task's earlier commands added.
type workflowLimits struct {
	r                                      *run
	activities, children, signals, cancels int
	attrsRead                              bool
	searchAttributes, memo                 map[string]*commonpb.Payload
}

func (r *run) workflowLimits() *workflowLimits {
	ended := map[int64]bool{}
	for _, e := range r.carry {
		switch e.Attributes.(type) {
		case *historypb.HistoryEvent_ActivityTaskCompletedEventAttributes, *historypb.HistoryEvent_ActivityTaskFailedEventAttributes,
			*historypb.HistoryEvent_ActivityTaskTimedOutEventAttributes, *historypb.HistoryEvent_ActivityTaskCanceledEventAttributes:
			ended[activityScheduledID(e)] = true
		}
		if id, ok := childClosedID(e); ok {
			ended[id] = true
		}
		if id, ok := externalDoneID(e); ok {
			ended[id] = true
		}
	}
	l := &workflowLimits{r: r}
	for s := range r.acts {
		if !ended[s] {
			l.activities++
		}
	}
	for id := range r.children {
		if !ended[id] {
			l.children++
		}
	}
	for id, x := range r.externals {
		switch {
		case ended[id]:
		case x.event.GetSignalExternalWorkflowExecutionInitiatedEventAttributes() != nil:
			l.signals++
		default:
			l.cancels++
		}
	}
	return l
}

// payload is the server's checkIfPayloadSizeExceedsLimit.
func (l *workflowLimits) payload(size int, cmd enumspb.CommandType, msg string, cause enumspb.WorkflowTaskFailedCause) error {
	o := &l.r.f.opts
	if l.r.f.checkBlobSize(size, o.BlobSizeLimitWarn, o.BlobSizeLimitError, cmd.String(), l.r.wfID, l.r.runID) != nil {
		return &badCommand{cause: cause, msg: msg, terminate: true}
	}
	return nil
}

// memoSize is the server's checkIfMemoSizeExceedsLimit.
func (l *workflowLimits) memoSize(memo *commonpb.Memo, cmd enumspb.CommandType, msg string, cause enumspb.WorkflowTaskFailedCause) error {
	o := &l.r.f.opts
	if l.r.f.checkBlobSize(protoSize(memo), o.MemoSizeLimitWarn, o.MemoSizeLimitError, cmd.String(), l.r.wfID, l.r.runID) != nil {
		return &badCommand{cause: cause, msg: msg, terminate: true}
	}
	return nil
}

// searchAttributeSizes is the server's
// checkIfSearchAttributesSizeExceedsLimit.
func (l *workflowLimits) searchAttributeSizes(sa *commonpb.SearchAttributes, cause enumspb.WorkflowTaskFailedCause) error {
	if err := validateSearchAttributeSizes(sa); err != nil {
		l.r.log.Warn("Search attributes size exceeds limits. Fail workflow.", "error", err)
		return &badCommand{cause: cause, msg: err.Error(), terminate: true}
	}
	return nil
}

// pending is the server's checkCountConstraint for one more of *n: it
// fails the task when as many are pending as the limit (no limit at zero
// or less). Otherwise it counts the new one.
func (l *workflowLimits) pending(n *int, limit int, what string, cause enumspb.WorkflowTaskFailedCause) error {
	if limit > 0 && *n >= limit {
		err := fmt.Sprintf("the number of %s, %d, has reached the per-workflow limit of %d", what, *n, limit)
		l.r.log.Error(err)
		return &badCommand{cause: cause, msg: err}
	}
	*n++
	return nil
}

// attributes are the run's search attributes and memo as the task's
// commands change them.
func (l *workflowLimits) attributes() (sa, memo map[string]*commonpb.Payload) {
	if !l.attrsRead {
		s, m := attributesOf(l.r.history)
		l.searchAttributes, l.memo, l.attrsRead = s.GetIndexedFields(), m.GetFields(), true
	}
	return l.searchAttributes, l.memo
}

// upsert checks an upsert of search attributes, and keeps it.
func (l *workflowLimits) upsert(cmd *commandpb.UpsertWorkflowSearchAttributesCommandAttributes) error {
	const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_SEARCH_ATTRIBUTES
	fields := cmd.GetSearchAttributes().GetIndexedFields()
	if err := l.payload(payloadsMapSize(fields), enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		"UpsertWorkflowSearchAttributesCommandAttributes exceeds size limit.", bad); err != nil {
		return err
	}
	sa, _ := l.attributes()
	merged := mergePayloads(maps.Clone(sa), fields)
	if err := l.searchAttributeSizes(&commonpb.SearchAttributes{IndexedFields: merged}, bad); err != nil {
		return err
	}
	l.searchAttributes = merged
	return nil
}

// modify checks a change of the memo, and keeps it.
func (l *workflowLimits) modify(cmd *commandpb.ModifyWorkflowPropertiesCommandAttributes) error {
	const bad = enumspb.WORKFLOW_TASK_FAILED_CAUSE_BAD_MODIFY_WORKFLOW_PROPERTIES_ATTRIBUTES
	fields := cmd.GetUpsertedMemo().GetFields()
	if err := l.payload(payloadsMapSize(fields), enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES,
		"ModifyWorkflowPropertiesCommandAttributes exceeds size limit.", bad); err != nil {
		return err
	}
	_, memo := l.attributes()
	merged := mergePayloads(maps.Clone(memo), fields)
	if err := l.memoSize(&commonpb.Memo{Fields: merged}, enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES,
		"ModifyWorkflowPropertiesCommandAttributes. Memo exceeds size limit.", bad); err != nil {
		return err
	}
	l.memo = merged
	return nil
}

// payloadsMapSize is the size the server measures of search attributes
// and memo fields (respondworkflowtaskcompleted's payloadsMapSize): the
// keys and the payloads' data.
func payloadsMapSize(fields map[string]*commonpb.Payload) int {
	n := 0
	for k, p := range fields {
		n += len(k) + len(p.GetData())
	}
	return n
}

// payloadsMapsSize is the server's common.GetPayloadsMapSize: the keys
// and the encoded Payloads.
func payloadsMapsSize(fields map[string]*commonpb.Payloads) int {
	n := 0
	for k, p := range fields {
		n += len(k) + protoSize(p)
	}
	return n
}

// commandSequence is the server's ValidateCommandSequence: a command that
// closes the workflow comes last, and every command is of a known type.
// The server refuses such a task without recording it.
func commandSequence(cmds []*commandpb.Command) error {
	closing := enumspb.COMMAND_TYPE_UNSPECIFIED
	for _, cmd := range cmds {
		if closing != enumspb.COMMAND_TYPE_UNSPECIFIED {
			types := make([]string, len(cmds))
			for i, c := range cmds {
				types[i] = c.GetCommandType().String()
			}
			return &badCommand{drop: true, msg: fmt.Sprintf("invalid command sequence: [%v], command %s must be the last command.",
				strings.Join(types, ", "), closing.String())}
		}
		switch cmd.GetCommandType() {
		case enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK, enumspb.COMMAND_TYPE_REQUEST_CANCEL_ACTIVITY_TASK,
			enumspb.COMMAND_TYPE_START_TIMER, enumspb.COMMAND_TYPE_CANCEL_TIMER, enumspb.COMMAND_TYPE_RECORD_MARKER,
			enumspb.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION, enumspb.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
			enumspb.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION, enumspb.COMMAND_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
			enumspb.COMMAND_TYPE_MODIFY_WORKFLOW_PROPERTIES, enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE,
			enumspb.COMMAND_TYPE_SCHEDULE_NEXUS_OPERATION, enumspb.COMMAND_TYPE_REQUEST_CANCEL_NEXUS_OPERATION:
		case enumspb.COMMAND_TYPE_CONTINUE_AS_NEW_WORKFLOW_EXECUTION, enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
			enumspb.COMMAND_TYPE_FAIL_WORKFLOW_EXECUTION, enumspb.COMMAND_TYPE_CANCEL_WORKFLOW_EXECUTION:
			closing = cmd.GetCommandType()
		default:
			return &badCommand{drop: true, msg: fmt.Sprintf("unknown command type: %v", cmd.GetCommandType())}
		}
	}
	return nil
}
