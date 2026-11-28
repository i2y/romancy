package temporalcompat

import (
	"encoding/json"
	"reflect"
	"unicode/utf8"

	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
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
