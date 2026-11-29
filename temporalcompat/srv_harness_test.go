package temporalcompat_test

// The compact-history assertion helpers in this file are adapted from
// go.temporal.io/server/common/testing/historyrequire (MIT license), and the
// poller is a port of the parts of go.temporal.io/server/tests/testcore's
// TaskPoller used by the ported functional tests (see NOTICE.md).

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	googleuuid "github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/operatorservice/v1"
	protocolpb "go.temporal.io/api/protocol/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	updatepb "go.temporal.io/api/update/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/temporalcompat"
)

const (
	// srvPollTimeout is the deadline of a poll, kept short so that a test
	// that expects no task does not wait long. The frontend answers a poll a
	// second before its deadline, as a Temporal server does, so each poll
	// waits 3s.
	srvPollTimeout = 4 * time.Second
	srvRPCTimeout  = 90 * time.Second
)

// --- small compatibility shims ----------------------------------------------
//
// The server tests spell a few helpers as package functions (payloads,
// payload, convert, tag, uuid, testcore and rpc). These values keep the ported
// bodies close to the server originals; their implementations use only the
// public SDK/API surface.

func srvUUID() string { return googleuuid.NewString() }

var payloads = srvPayloadsShim{}

type srvPayloadsShim struct{}

func srvMustPayloads(values ...any) *commonpb.Payloads {
	ps, err := converter.GetDefaultDataConverter().ToPayloads(values...)
	if err != nil {
		panic(err)
	}
	return ps
}

func (srvPayloadsShim) EncodeString(v string) *commonpb.Payloads { return srvMustPayloads(v) }
func (srvPayloadsShim) EncodeBytes(v []byte) *commonpb.Payloads  { return srvMustPayloads(v) }
func (srvPayloadsShim) Encode(values ...any) (*commonpb.Payloads, error) {
	return converter.GetDefaultDataConverter().ToPayloads(values...)
}

func (srvPayloadsShim) ToString(ps *commonpb.Payloads) string {
	if ps == nil {
		return ""
	}
	parts := make([]string, 0, len(ps.Payloads))
	for _, p := range ps.Payloads {
		parts = append(parts, string(p.GetData()))
	}
	return strings.Join(parts, ",")
}

var payload = srvPayloadShim{}

type srvPayloadShim struct{}

func (srvPayloadShim) EncodeString(v string) *commonpb.Payload {
	p, err := converter.GetDefaultDataConverter().ToPayload(v)
	if err != nil {
		panic(err)
	}
	return p
}

func (srvPayloadShim) EncodeBytes(v []byte) *commonpb.Payload {
	p, err := converter.GetDefaultDataConverter().ToPayload(v)
	if err != nil {
		panic(err)
	}
	return p
}

func (srvPayloadShim) Encode(v any) (*commonpb.Payload, error) {
	return converter.GetDefaultDataConverter().ToPayload(v)
}

func (srvPayloadShim) Decode(p *commonpb.Payload, value any) error {
	return converter.GetDefaultDataConverter().FromPayload(p, value)
}

var convert = srvConvertShim{}

type srvConvertShim struct{}

func (srvConvertShim) Int32ToString(v int32) string { return strconv.FormatInt(int64(v), 10) }
func (srvConvertShim) IntToString(v int) string     { return strconv.Itoa(v) }

type srvLogField struct{}

type srvLoggerShim struct{}

func (srvLoggerShim) Info(string, ...any)  {}
func (srvLoggerShim) Error(string, ...any) {}
func (srvLoggerShim) Debug(string, ...any) {}
func (srvLoggerShim) Warn(string, ...any)  {}
func (srvLoggerShim) Fatal(string, ...any) {}

var tag = srvTagShim{}

type srvTagShim struct{}

func (srvTagShim) Error(error) srvLogField                { return srvLogField{} }
func (srvTagShim) WorkflowRunID(string) srvLogField       { return srvLogField{} }
func (srvTagShim) WorkflowNamespace(string) srvLogField   { return srvLogField{} }
func (srvTagShim) WorkflowID(string) srvLogField          { return srvLogField{} }
func (srvTagShim) WorkflowActivityID(string) srvLogField  { return srvLogField{} }
func (srvTagShim) Counter(any) srvLogField                { return srvLogField{} }
func (srvTagShim) NewInt(string, any) srvLogField         { return srvLogField{} }
func (srvTagShim) NewDurationTag(string, any) srvLogField { return srvLogField{} }
func (srvTagShim) Number(any) srvLogField                 { return srvLogField{} }

var consts = srvConstsShim{
	ErrWorkflowClosing:      errors.New("workflow operation can not be applied because workflow is closing"),
	ErrDuplicate:            errors.New("duplicate task"),
	ErrActivityTaskNotFound: serviceerror.NewNotFound("invalid activityID or activity already timed out or invoking workflow is completed"),
	// go.temporal.io/server/service/history/consts.
	ErrWorkflowTaskNotScheduled:                serviceerror.NewWorkflowNotReady("Workflow task is not scheduled yet."),
	ErrWorkflowClosedBeforeWorkflowTaskStarted: serviceerror.NewWorkflowNotReady("Workflow execution closed before WorkflowTaskStarted event"),
}

type srvConstsShim struct {
	ErrWorkflowClosing                         error
	ErrDuplicate                               error
	ErrActivityTaskNotFound                    error
	ErrWorkflowTaskNotScheduled                error
	ErrWorkflowClosedBeforeWorkflowTaskStarted error
}

var rpc = srvRPCShim{}

type srvRPCShim struct{}

func (srvRPCShim) NewContextWithTimeoutAndVersionHeaders(d time.Duration) (context.Context, context.CancelFunc) {
	if d > srvRPCTimeout {
		d = srvRPCTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	return srvVersionHeaders(ctx), cancel
}

// srvVersionHeaders is the server's headers.SetVersions: the requests of
// its tests name the features the server supports.
func srvVersionHeaders(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "client-name", "temporal-server", "supported-features", "follows-next-run-id")
}

var util = srvUtilShim{}

type srvUtilShim struct{}

// InterruptibleSleep is go.temporal.io/server/common/util.InterruptibleSleep.
func (srvUtilShim) InterruptibleSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

var srvCommon = srvCommonShim{MinLongPollTimeout: 2 * time.Second}

type srvCommonShim struct {
	// MinLongPollTimeout is the server's common.MinLongPollTimeout. The
	// unqualified package name is occupied in this test package, so a ported
	// test that needs the server's spelling uses a local `common := srvCommon`.
	MinLongPollTimeout time.Duration
}

// IsContextDeadlineExceededErr is the server's common.IsContextDeadlineExceededErr.
func (srvCommonShim) IsContextDeadlineExceededErr(err error) bool {
	var deadlineExceeded *serviceerror.DeadlineExceeded
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &deadlineExceeded)
}

var protoutils = srvProtoutilsShim{}

type srvProtoutilsShim struct{}

func (srvProtoutilsShim) MarshalAny(t require.TestingT, msg proto.Message) *anypb.Any {
	if th, ok := t.(interface{ Helper() }); ok {
		th.Helper()
	}
	packed, err := anypb.New(msg)
	require.NoError(t, err)
	return packed
}

var testcore = srvTestcoreShim{WaitForESToSettle: 300 * time.Millisecond, ErrNoTasks: errSrvNoTasks, ClientSuiteLimit: 10, DefaultPageSize: 5}

type srvTestcoreShim struct {
	WaitForESToSettle time.Duration
	ErrNoTasks        error
	ClientSuiteLimit  int
	// DefaultPageSize is the server functional tests' page size (5).
	DefaultPageSize int
}

// UseSQLVisibility is true here: temporalcompat has SQL-backed visibility,
// so the server tests' Elasticsearch-only branches do not apply.
func (srvTestcoreShim) UseSQLVisibility() bool { return true }

func (srvTestcoreShim) NewContext() context.Context {
	return srvVersionHeaders(srvContextWithTimeout(srvRPCTimeout))
}

func (srvTestcoreShim) RandomizeStr(id string) string {
	return fmt.Sprintf("%v-%v", id, srvUUID())
}

func (srvTestcoreShim) DecodeString(t require.TestingT, pls *commonpb.Payloads) string {
	if th, ok := t.(interface{ Helper() }); ok {
		th.Helper()
	}
	var str string
	err := converter.GetDefaultDataConverter().FromPayloads(pls, &str)
	require.NoError(t, err)
	return str
}

// srvContextWithTimeout returns a bounded context in the shape of the server
// harness's NewContext (whose caller does not receive a cancel function).
func srvContextWithTimeout(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	time.AfterFunc(d, cancel)
	return ctx
}

func (srvTestcoreShim) WithDumpHistory(o *srvPollWorkflowTaskOptions)    { o.DumpHistory = true }
func (srvTestcoreShim) WithNoDumpCommands(o *srvPollWorkflowTaskOptions) { o.DumpCommands = false }
func (srvTestcoreShim) WithDropTask(o *srvPollWorkflowTaskOptions)       { o.DropTask = true }
func (srvTestcoreShim) WithPollSticky(o *srvPollWorkflowTaskOptions)     { o.PollSticky = true }
func (srvTestcoreShim) WithRespondSticky(o *srvPollWorkflowTaskOptions)  { o.RespondSticky = true }
func (srvTestcoreShim) WithExpectedAttemptCount(c int) srvPollWorkflowTaskOptionFunc {
	return func(o *srvPollWorkflowTaskOptions) { o.ExpectedAttemptCount = c }
}
func (srvTestcoreShim) WithRetries(c int) srvPollWorkflowTaskOptionFunc {
	return func(o *srvPollWorkflowTaskOptions) { o.Retries = c }
}
func (srvTestcoreShim) WithoutRetries(o *srvPollWorkflowTaskOptions) { o.Retries = 1 }
func (srvTestcoreShim) WithForceNewWorkflowTask(o *srvPollWorkflowTaskOptions) {
	o.ForceNewWorkflowTask = true
}

// Additional package shims used by the ported tests. Only the parts the tests
// use are represented.

var failure = srvFailureShim{}

type srvFailureShim struct{}

func (srvFailureShim) NewServerFailure(message string, nonRetryable bool) *failurepb.Failure {
	return &failurepb.Failure{
		Message: message,
		FailureInfo: &failurepb.Failure_ServerFailureInfo{ServerFailureInfo: &failurepb.ServerFailureInfo{
			NonRetryable: nonRetryable,
		}},
	}
}

var timestamp = srvTimestampShim{}

type srvTimestampShim struct{}

func (srvTimestampShim) TimeValue(t *timestamppb.Timestamp) time.Time { return srvTimeValue(t) }

var headers = srvHeadersShim{
	ClientNameJavaSDK:       "temporal-java",
	SupportedServerVersions: ">=1.0.0 <2.0.0",
}

type srvHeadersShim struct {
	ClientNameJavaSDK       string
	SupportedServerVersions string
}

// SetVersionsForTests is the server's: the request carries the client's
// headers.
func (srvHeadersShim) SetVersionsForTests(ctx context.Context, clientVersion, clientName, supportedServerVersions, supportedFeatures string) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.New(map[string]string{
		"client-name": clientName, "client-version": clientVersion,
		"supported-server-versions": supportedServerVersions, "supported-features": supportedFeatures,
	}))
}

var searchattribute = srvSearchAttributeShim{
	TemporalWorkerDeploymentVersion:    "TemporalWorkerDeploymentVersion",
	TemporalWorkerDeployment:           "TemporalWorkerDeployment",
	TemporalWorkflowVersioningBehavior: "TemporalWorkflowVersioningBehavior",
	BatcherUser:                        "BatcherUser",
	BatcherNamespace:                   "BatcherNamespace",
	BinaryChecksums:                    "BinaryChecksums",
	BuildIds:                           "BuildIds",
	CloseTime:                          "CloseTime",
	ExecutionStatus:                    "ExecutionStatus",
	ScheduleID:                         "ScheduleId",
	TemporalNamespaceDivision:          "TemporalNamespaceDivision",
	TemporalScheduledById:              "TemporalScheduledById",
	TemporalScheduledStartTime:         "TemporalScheduledStartTime",
}

type srvSearchAttributeShim struct {
	MetadataType                       string
	TestNameTypeMap                    srvSearchAttributeNameTypeMap
	TemporalWorkerDeploymentVersion    string
	TemporalWorkerDeployment           string
	TemporalWorkflowVersioningBehavior string
	BatcherUser                        string
	BatcherNamespace                   string
	BinaryChecksums                    string
	BuildIds                           string
	CloseTime                          string
	ExecutionStatus                    string
	ScheduleID                         string
	TemporalNamespaceDivision          string
	TemporalScheduledById              string
	TemporalScheduledStartTime         string
}

// QueryWithAnyNamespaceDivision is the server's: the query matches every
// namespace division. An empty query is the namespace-division clause alone.
func (srvSearchAttributeShim) QueryWithAnyNamespaceDivision(query string) string {
	const matchAnyNamespaceDivision = "TemporalNamespaceDivision IS NULL OR TemporalNamespaceDivision IS NOT NULL"
	if strings.TrimSpace(query) == "" {
		return matchAnyNamespaceDivision
	}
	return fmt.Sprintf(`(%s) AND (%s)`, query, matchAnyNamespaceDivision)
}

// srvSearchAttributeMetadataType is searchattribute.MetadataType.
const srvSearchAttributeMetadataType = "type"

func init() {
	searchattribute.MetadataType = srvSearchAttributeMetadataType
	// searchattribute.TestNameTypeMap: the custom search attributes of the
	// server's functional test cluster.
	searchattribute.TestNameTypeMap = srvSearchAttributeNameTypeMap{Custom: map[string]enumspb.IndexedValueType{
		"CustomIntField":      enumspb.INDEXED_VALUE_TYPE_INT,
		"CustomTextField":     enumspb.INDEXED_VALUE_TYPE_TEXT,
		"CustomKeywordField":  enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		"CustomDatetimeField": enumspb.INDEXED_VALUE_TYPE_DATETIME,
		"CustomDoubleField":   enumspb.INDEXED_VALUE_TYPE_DOUBLE,
		"CustomBoolField":     enumspb.INDEXED_VALUE_TYPE_BOOL,

		"Int01":         enumspb.INDEXED_VALUE_TYPE_INT,
		"Int02":         enumspb.INDEXED_VALUE_TYPE_INT,
		"Int03":         enumspb.INDEXED_VALUE_TYPE_INT,
		"Text01":        enumspb.INDEXED_VALUE_TYPE_TEXT,
		"Keyword01":     enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		"Keyword02":     enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		"Keyword03":     enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		"Datetime01":    enumspb.INDEXED_VALUE_TYPE_DATETIME,
		"Double01":      enumspb.INDEXED_VALUE_TYPE_DOUBLE,
		"Bool01":        enumspb.INDEXED_VALUE_TYPE_BOOL,
		"KeywordList01": enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	}}
}

// srvSearchAttributePredefined is the server's predefined search
// attributes (searchattribute/defs.go), which NameTypeMap.getType finds
// after the custom ones.
var srvSearchAttributePredefined = map[string]enumspb.IndexedValueType{
	"TemporalChangeVersion":              enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BinaryChecksums":                    enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BuildIds":                           enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BatcherNamespace":                   enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"BatcherUser":                        enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalScheduledStartTime":         enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"TemporalScheduledById":              enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalSchedulePaused":             enumspb.INDEXED_VALUE_TYPE_BOOL,
	"TemporalNamespaceDivision":          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalPauseInfo":                  enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"TemporalWorkerDeploymentVersion":    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkflowVersioningBehavior": enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkerDeployment":           enumspb.INDEXED_VALUE_TYPE_KEYWORD,
}

// srvSearchAttributeNameTypeMap is the part of searchattribute.NameTypeMap
// the ported tests use: custom field names to their types.
type srvSearchAttributeNameTypeMap struct {
	Custom map[string]enumspb.IndexedValueType
}

// typeOf is NameTypeMap.getType with the custom and predefined
// categories, as Encode looks names up.
func (m *srvSearchAttributeNameTypeMap) typeOf(name string) (enumspb.IndexedValueType, error) {
	if t, ok := m.Custom[name]; ok {
		return t, nil
	}
	if t, ok := srvSearchAttributePredefined[name]; ok {
		return t, nil
	}
	return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, fmt.Errorf("invalid search attribute name: %s", name)
}

// Encode is the server's searchattribute.Encode: default-converter
// payloads, with the type metadata of the type the map gives. A name the
// map does not have keeps its payload without metadata, and Encode
// returns the last such error.
func (srvSearchAttributeShim) Encode(values map[string]any, nameTypeMap *srvSearchAttributeNameTypeMap) (*commonpb.SearchAttributes, error) {
	if len(values) == 0 {
		return nil, nil
	}
	fields := make(map[string]*commonpb.Payload, len(values))
	var lastErr error
	for name, value := range values {
		p, err := converter.GetDefaultDataConverter().ToPayload(value)
		if err != nil {
			lastErr = err
			fields[name] = nil
			continue
		}
		fields[name] = p
		if nameTypeMap != nil {
			typ, err := nameTypeMap.typeOf(name)
			if err != nil {
				lastErr = err
				continue
			}
			srvSetSearchAttributeType(p, typ)
		}
	}
	return &commonpb.SearchAttributes{IndexedFields: fields}, lastErr
}

// EncodeValue is the server's searchattribute.EncodeValue.
func (srvSearchAttributeShim) EncodeValue(value any, typ enumspb.IndexedValueType) (*commonpb.Payload, error) {
	p, err := converter.GetDefaultDataConverter().ToPayload(value)
	if err != nil {
		return nil, err
	}
	srvSetSearchAttributeType(p, typ)
	return p, nil
}

// srvSetSearchAttributeType is the server's setMetadataType.
func srvSetSearchAttributeType(p *commonpb.Payload, typ enumspb.IndexedValueType) {
	if typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
		return
	}
	if p.Metadata == nil {
		p.Metadata = map[string][]byte{}
	}
	p.Metadata[srvSearchAttributeMetadataType] = []byte(typ.String())
}

type srvDynamicConfigSetting struct{ name string }

func (s srvDynamicConfigSetting) Key() srvDynamicConfigSetting { return s }

var dynamicconfig = srvDynamicConfigShim{
	EnableRequestIdRefLinks:                                       srvDynamicConfigSetting{"EnableRequestIdRefLinks"},
	MaxCallbacksPerWorkflow:                                       srvDynamicConfigSetting{"MaxCallbacksPerWorkflow"},
	WorkflowIdReuseMinimalInterval:                                srvDynamicConfigSetting{"WorkflowIdReuseMinimalInterval"},
	WorkflowExecutionMaxInFlightUpdates:                           srvDynamicConfigSetting{"WorkflowExecutionMaxInFlightUpdates"},
	WorkflowExecutionMaxInFlightUpdatePayloads:                    srvDynamicConfigSetting{"WorkflowExecutionMaxInFlightUpdatePayloads"},
	WorkflowExecutionMaxTotalUpdates:                              srvDynamicConfigSetting{"WorkflowExecutionMaxTotalUpdates"},
	WorkflowExecutionMaxTotalUpdatesSuggestContinueAsNewThreshold: srvDynamicConfigSetting{"WorkflowExecutionMaxTotalUpdatesSuggestContinueAsNewThreshold"},
	HistorySizeSuggestContinueAsNew:                               srvDynamicConfigSetting{"HistorySizeSuggestContinueAsNew"},
}

type srvDynamicConfigShim struct {
	EnableRequestIdRefLinks                                       srvDynamicConfigSetting
	MaxCallbacksPerWorkflow                                       srvDynamicConfigSetting
	WorkflowIdReuseMinimalInterval                                srvDynamicConfigSetting
	WorkflowExecutionMaxInFlightUpdates                           srvDynamicConfigSetting
	WorkflowExecutionMaxInFlightUpdatePayloads                    srvDynamicConfigSetting
	WorkflowExecutionMaxTotalUpdates                              srvDynamicConfigSetting
	WorkflowExecutionMaxTotalUpdatesSuggestContinueAsNewThreshold srvDynamicConfigSetting
	HistorySizeSuggestContinueAsNew                               srvDynamicConfigSetting
}

var worker_versioning = srvWorkerVersioningShim{UnversionedSearchAttribute: "unversioned"}

type srvWorkerVersioningShim struct {
	UnversionedSearchAttribute string
}

// The build-ID search attribute values of go.temporal.io/server/common/worker_versioning.
func (srvWorkerVersioningShim) UnversionedBuildIdSearchAttribute(buildID string) string {
	return "unversioned:" + buildID
}
func (srvWorkerVersioningShim) VersionedBuildIdSearchAttribute(buildID string) string {
	return "versioned:" + buildID
}

var scheduler = srvSchedulerShim{
	WorkflowIDPrefix:  "temporal-sys-scheduler:",
	WorkflowType:      "temporal-sys-scheduler-workflow",
	NamespaceDivision: "TemporalScheduler",
}

type srvSchedulerShim struct {
	WorkflowIDPrefix  string
	WorkflowType      string
	NamespaceDivision string
}

var protorequire = srvProtoRequireShim{}

type srvProtoRequireShim struct{}

// ProtoSliceEqual is common/testing/protorequire's: two slices of protos of
// the same length whose elements are equal one by one.
func (srvProtoRequireShim) ProtoSliceEqual(t require.TestingT, a, b any) {
	if th, ok := t.(interface{ Helper() }); ok {
		th.Helper()
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Len() != bv.Len() {
		t.FailNow()
	}
	for i := 0; i < av.Len(); i++ {
		x, _ := av.Index(i).Interface().(proto.Message)
		y, _ := bv.Index(i).Interface().(proto.Message)
		if !proto.Equal(x, y) {
			require.Fail(t, fmt.Sprintf("Proto mismatch at index %d:\nwant: %v\ngot:  %v", i, x, y))
		}
	}
}

var srvUpdatePkg = srvUpdateShim{AbortedByWorkflowClosingErr: serviceerror.NewNotFound("workflow update was aborted by closing workflow")}

type srvUpdateShim struct {
	AbortedByWorkflowClosingErr error
}

var callbacks = srvCallbacksShim{
	AllowedAddresses: srvDynamicConfigSetting{"AllowedAddresses"},
}

type srvCallbacksShim struct {
	AllowedAddresses srvDynamicConfigSetting
}

// testhooks names the server test hooks that ported tests refer to. They do
// not exist in temporalcompat; subtests that need one skip before InjectHook.
var testhooks = srvTesthooksShim{
	UpdateWithStartInBetweenLockAndStart:  srvTesthooksKey("UpdateWithStartInBetweenLockAndStart"),
	UpdateWithStartOnClosingWorkflowRetry: srvTesthooksKey("UpdateWithStartOnClosingWorkflowRetry"),
}

type srvTesthooksKey string

type srvTesthooksShim struct {
	UpdateWithStartInBetweenLockAndStart  srvTesthooksKey
	UpdateWithStartOnClosingWorkflowRetry srvTesthooksKey
}

// --- suite/environment --------------------------------------------------------

type srvNamespace string

func (n srvNamespace) String() string { return string(n) }

type srvNamespaceID string

func (n srvNamespaceID) String() string { return string(n) }

type srvSuite struct {
	*require.Assertions
	t      *testing.T
	env    *env
	Logger srvLoggerShim

	taskQueue string
	worker    worker.Worker
	history   srvHistoryRequire
	// updates counts the update requests the suite sends in the background
	// (sendUpdateInternal), which its cleanup lets finish before the frontend
	// closes: a server's test cluster outlives the test, so a request still on
	// its way when the test returns completes there.
	updates *sync.WaitGroup
}

// srvUpdateDrain bounds how long a suite's cleanup waits for its update
// requests still on their way.
const srvUpdateDrain = 3 * time.Second

func newSrvSuite(t *testing.T, adjust func(*temporalcompat.Options), queues ...string) *srvSuite {
	t.Helper()
	if len(queues) == 0 {
		queues = []string{"srv-tq"}
	}
	// As in the server's suites, the SDK worker's queue is separate from the
	// hard-coded queue a hand poller uses, so an SDK poller never takes the hand
	// poller's tasks.
	const sdkQueue = "srv-sdk-tq"
	// srv-tv-tq is the queue returned by testvars.New(t).TaskQueue(), and
	// srv-tv-tq-N those of its subtests' test vars.
	allQueues := append(append([]string{}, queues...), sdkQueue, "srv-tv-tq")
	for i := 1; i <= srvSubtestQueues; i++ {
		allQueues = append(allQueues, srvSubtestQueue(i))
	}
	e := newEnvWith(t, func(o *temporalcompat.Options) {
		o.ShowInternalErrorDetails = true
		// As the server's functional test cluster (testcore's dynamic
		// config overrides).
		o.WorkflowTaskHeartbeatTimeout = 5 * time.Second
		o.EnableEagerWorkflowStart = true
		for _, q := range allQueues {
			if q != "" && !slicesContains(o.TaskQueues, q) {
				o.TaskQueues = append(o.TaskQueues, q)
			}
		}
		if adjust != nil {
			adjust(o)
		}
	}, worker.Options{}, nil)

	w := worker.New(e.client, sdkQueue, worker.Options{})
	if err := w.Start(); err != nil {
		t.Fatalf("start SDK worker on %q: %v", sdkQueue, err)
	}
	t.Cleanup(w.Stop)
	updates := &sync.WaitGroup{}
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() { updates.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(srvUpdateDrain):
		}
	})

	return &srvSuite{
		Assertions: require.New(t),
		t:          t,
		env:        e,
		taskQueue:  sdkQueue,
		worker:     w,
		history:    newSrvHistoryRequire(t),
		updates:    updates,
	}
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

func (s *srvSuite) T() *testing.T { return s.t }

func (s *srvSuite) Require() *require.Assertions { return s.Assertions }

func (s *srvSuite) Run(name string, f func()) bool {
	return s.t.Run(name, func(t *testing.T) {
		oldT, oldAssertions, oldHistory := s.t, s.Assertions, s.history
		s.t, s.Assertions, s.history = t, require.New(t), newSrvHistoryRequire(t)
		defer func() { s.t, s.Assertions, s.history = oldT, oldAssertions, oldHistory }()
		f()
	})
}

func (s *srvSuite) FrontendClient() workflowservice.WorkflowServiceClient {
	return s.env.client.WorkflowService()
}

func (s *srvSuite) OperatorClient() operatorservice.OperatorServiceClient {
	return s.env.client.OperatorService()
}

func (s *srvSuite) Namespace() srvNamespace { return srvNamespace(temporalcompat.Namespace) }

func (s *srvSuite) NamespaceID() srvNamespaceID {
	return srvNamespaceID(googleuuid.NewSHA1(googleuuid.NameSpaceOID, []byte("romancy-temporalcompat:"+temporalcompat.Namespace)).String())
}

// ForeignNamespace has no second namespace behind it. Tests that need one are
// skipped before they use it; this value only keeps the ported shape visible.
func (s *srvSuite) ForeignNamespace() srvNamespace { return "foreign-namespace" }

func (s *srvSuite) SdkClient() client.Client { return s.env.client }
func (s *srvSuite) Worker() worker.Worker    { return s.worker }
func (s *srvSuite) TaskQueue() string        { return s.taskQueue }

// srvSkipUnderRace skips a ported test whose timing leaves less room than
// the race detector's slowdown takes away; it runs without the detector.
func srvSkipUnderRace(t *testing.T, why string) {
	t.Helper()
	if raceDetector {
		t.Skip("timing, under the race detector: " + why)
	}
}

// InjectHook is the shape of the server harness hook injection. There are no
// hooks behind it; every ported subtest that uses one skips first.
func (s *srvSuite) InjectHook(srvTesthooksKey, any) func() { return func() {} }

// OverrideDynamicConfig changes the frontend's setting that stands for a
// server's dynamic config. A setting with no such counterpart is left as it
// is: tests that rely on one are skipped before they get here.
func (s *srvSuite) OverrideDynamicConfig(setting srvDynamicConfigSetting, value any) func() {
	switch setting.name {
	case dynamicconfig.WorkflowIdReuseMinimalInterval.name:
		return temporalcompat.SetWorkflowIDReuseMinimalInterval(s.env.frontend, srvDuration(s.t, value))
	case dynamicconfig.EnableRequestIdRefLinks.name:
		on, ok := value.(bool)
		require.True(s.t, ok, "EnableRequestIdRefLinks takes a bool")
		return temporalcompat.SetEnableRequestIdRefLinks(s.env.frontend, on)
	case dynamicconfig.WorkflowExecutionMaxInFlightUpdates.name:
		n, ok := value.(int)
		require.True(s.t, ok, "WorkflowExecutionMaxInFlightUpdates takes an int")
		return temporalcompat.SetMaxInFlightUpdates(s.env.frontend, n)
	case dynamicconfig.WorkflowExecutionMaxInFlightUpdatePayloads.name:
		n, ok := value.(int)
		require.True(s.t, ok, "WorkflowExecutionMaxInFlightUpdatePayloads takes an int")
		return temporalcompat.SetMaxInFlightUpdatePayloads(s.env.frontend, n)
	case dynamicconfig.WorkflowExecutionMaxTotalUpdates.name:
		n, ok := value.(int)
		require.True(s.t, ok, "WorkflowExecutionMaxTotalUpdates takes an int")
		return temporalcompat.SetMaxTotalUpdates(s.env.frontend, n)
	case dynamicconfig.WorkflowExecutionMaxTotalUpdatesSuggestContinueAsNewThreshold.name:
		share, ok := value.(float64)
		require.True(s.t, ok, "WorkflowExecutionMaxTotalUpdatesSuggestContinueAsNewThreshold takes a float64")
		return temporalcompat.SetMaxTotalUpdatesSuggestContinueAsNew(s.env.frontend, share)
	case dynamicconfig.HistorySizeSuggestContinueAsNew.name:
		n, ok := value.(int)
		require.True(s.t, ok, "HistorySizeSuggestContinueAsNew takes an int")
		return temporalcompat.SetHistorySizeSuggestContinueAsNew(s.env.frontend, int64(n))
	}
	return func() {}
}

// srvDuration is a duration setting's value as the server's dynamic config
// reads it: an int is seconds.
func srvDuration(t *testing.T, value any) time.Duration {
	switch v := value.(type) {
	case time.Duration:
		return v
	case int:
		return time.Duration(v) * time.Second
	}
	t.Fatalf("a duration setting of %T", value)
	return 0
}

func (s *srvSuite) GetHistoryFunc(namespace string, execution *commonpb.WorkflowExecution) func() []*historypb.HistoryEvent {
	return func() []*historypb.HistoryEvent {
		historyResponse, err := s.FrontendClient().GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace:       namespace,
			Execution:       execution,
			MaximumPageSize: 5, // Use small page size to force pagination code path
		})
		require.NoError(s.t, err)

		events := historyResponse.History.Events
		for historyResponse.NextPageToken != nil {
			historyResponse, err = s.FrontendClient().GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
				Namespace:     namespace,
				Execution:     execution,
				NextPageToken: historyResponse.NextPageToken,
			})
			require.NoError(s.t, err)
			events = append(events, historyResponse.History.Events...)
		}

		return events
	}
}

func (s *srvSuite) GetHistory(namespace string, execution *commonpb.WorkflowExecution) []*historypb.HistoryEvent {
	return s.GetHistoryFunc(namespace, execution)()
}

func (s *srvSuite) SendSignal(nsName string, execution *commonpb.WorkflowExecution, signalName string,
	input *commonpb.Payloads, identity string) error {
	_, err := s.FrontendClient().SignalWorkflowExecution(testcore.NewContext(), &workflowservice.SignalWorkflowExecutionRequest{
		Namespace:         nsName,
		WorkflowExecution: execution,
		SignalName:        signalName,
		Input:             input,
		Identity:          identity,
	})
	return err
}

func (s *srvSuite) DecodePayloadsString(ps *commonpb.Payloads) string {
	s.t.Helper()
	var r string
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &r))
	return r
}

func (s *srvSuite) DecodePayloadsInt(ps *commonpb.Payloads) int {
	s.t.Helper()
	var r int
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &r))
	return r
}

func (s *srvSuite) DecodePayloadsByteSliceInt32(ps *commonpb.Payloads) (r int32) {
	s.t.Helper()
	var buf []byte
	s.NoError(converter.GetDefaultDataConverter().FromPayloads(ps, &buf))
	s.NoError(binary.Read(bytes.NewReader(buf), binary.LittleEndian, &r))
	return
}

func (s *srvSuite) EqualHistory(expected string, actual *historypb.History) {
	s.t.Helper()
	require.NotNil(s.t, actual)
	s.EqualHistoryEvents(expected, actual.GetEvents())
}

func (s *srvSuite) EqualHistoryEvents(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEvents(expected, actual)
}

func (s *srvSuite) EqualHistoryEventsSuffix(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEventsSuffix(expected, actual)
}

func (s *srvSuite) EqualHistoryEventsPrefix(expected string, actual []*historypb.HistoryEvent) {
	s.t.Helper()
	s.history.EqualHistoryEventsPrefix(expected, actual)
}

func (s *srvSuite) ProtoEqual(expected, actual proto.Message) {
	s.t.Helper()
	require.Truef(s.t, proto.Equal(expected, actual), "protobuf messages differ\nexpected: %v\nactual:   %v", expected, actual)
}

func (s *srvSuite) EqualExportedValues(expected, actual any) {
	s.t.Helper()
	ep, eok := expected.(proto.Message)
	ap, aok := actual.(proto.Message)
	if eok && aok {
		require.Truef(s.t, proto.Equal(ep, ap), "protobuf messages differ\nexpected: %v\nactual:   %v", ep, ap)
		return
	}
	require.EqualExportedValues(s.t, expected, actual)
}

func (s *srvSuite) PrintHistoryEvents(events []*historypb.HistoryEvent) {
	s.t.Helper()
	fmt.Print(s.history.formatHistoryEvents(events, false), "\n")
}

func (s *srvSuite) PrintHistoryEventsCompact(events []*historypb.HistoryEvent) {
	s.t.Helper()
	fmt.Print(s.history.formatHistoryEvents(events, true), "\n")
}

func (s *srvSuite) DurationNear(value, target, tolerance time.Duration) {
	s.t.Helper()
	s.Greater(value, target-tolerance)
	s.Less(value, target+tolerance)
}

func (s *srvSuite) ProtoElementsMatch(expected, actual any) {
	s.t.Helper()
	ev := reflect.ValueOf(expected)
	av := reflect.ValueOf(actual)
	require.Equal(s.t, ev.Len(), av.Len(), "protobuf slice lengths differ")
	used := make([]bool, av.Len())
	for i := 0; i < ev.Len(); i++ {
		ep, ok := ev.Index(i).Interface().(proto.Message)
		require.True(s.t, ok, "expected element %d is not a proto message", i)
		found := false
		for j := 0; j < av.Len(); j++ {
			if used[j] {
				continue
			}
			ap, ok := av.Index(j).Interface().(proto.Message)
			if ok && proto.Equal(ep, ap) {
				used[j] = true
				found = true
				break
			}
		}
		require.True(s.t, found, "no actual protobuf element matches expected element %d: %v", i, ep)
	}
}

func (s *srvSuite) WaitForHistoryEvents(expected string, reader func() []*historypb.HistoryEvent, waitFor, tick time.Duration) {
	s.t.Helper()
	s.history.WaitForHistoryEvents(expected, reader, waitFor, tick)
}

func (s *srvSuite) WaitForHistoryEventsSuffix(expected string, reader func() []*historypb.HistoryEvent, waitFor, tick time.Duration) {
	s.t.Helper()
	s.history.WaitForHistoryEventsSuffix(expected, reader, waitFor, tick)
}

// --- testvars subset -----------------------------------------------------------

type srvTestVars struct {
	testName  string
	taskQueue string
	values    map[string]any
	numbers   map[string]int
	mu        *sync.Mutex
}

func newSrvTestVars(t *testing.T, taskQueue string) *srvTestVars {
	return &srvTestVars{testName: strings.ReplaceAll(t.Name(), "/", "_"), taskQueue: taskQueue, values: map[string]any{}, numbers: map[string]int{}, mu: &sync.Mutex{}}
}

// testvars is the small part of go.temporal.io/server/common/testing/testvars
// used by the ported tests. Every test runs in its own frontend, which must
// know every queue it serves: a test's task queue is srv-tv-tq, and each of
// its first srvSubtestQueues subtests gets one of its own, as the server's
// testvars name the queue after the (sub)test, so that a run a subtest
// leaves open (a continue-as-new) does not hand its tasks to the next one.
var testvars = srvTestvarsFactory{}

type srvTestvarsFactory struct{}

const srvSubtestQueues = 32

func srvSubtestQueue(i int) string { return fmt.Sprintf("srv-tv-tq-%d", i) }

// srvSubtests numbers the subtests of each test that made test vars, by
// test name.
var srvSubtests = struct {
	sync.Mutex
	byTest map[string]map[string]int
}{byTest: map[string]map[string]int{}}

func (srvTestvarsFactory) New(t *testing.T) *srvTestVars {
	top, _, sub := strings.Cut(t.Name(), "/")
	if !sub {
		return newSrvTestVars(t, "srv-tv-tq")
	}
	srvSubtests.Lock()
	n := srvSubtests.byTest[top]
	if n == nil {
		n = map[string]int{}
		srvSubtests.byTest[top] = n
	}
	i, ok := n[t.Name()]
	if !ok {
		i = len(n) + 1
		n[t.Name()] = i
	}
	srvSubtests.Unlock()
	if i > srvSubtestQueues {
		return newSrvTestVars(t, "srv-tv-tq")
	}
	return newSrvTestVars(t, srvSubtestQueue(i))
}

func (tv *srvTestVars) unique(key string) string { return tv.testName + "_" + key }

// stringValue is testvars' getOrCreate: the number a With...Number clone
// set applies from the first read on.
func (tv *srvTestVars) stringValue(key string) string {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	v, ok := tv.values[key]
	if !ok {
		v = tv.unique(key)
		tv.values[key] = v
	}
	if n, ok := tv.numbers[key]; ok {
		return fmt.Sprintf("%s_%d", v.(string), n)
	}
	return v.(string)
}

func (tv *srvTestVars) uuidValue(key string) string {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	if _, numbered := tv.numbers[key]; numbered {
		// testvars' uuidNSetter: a numbered clone gets a new UUID, not a
		// number appended to the unnumbered value.
		return srvUUID()
	}
	v, ok := tv.values[key]
	if !ok {
		v = srvUUID()
		tv.values[key] = v
	}
	return v.(string)
}

func (tv *srvTestVars) clone() *srvTestVars {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	out := *tv
	out.values = make(map[string]any, len(tv.values))
	for k, v := range tv.values {
		out.values[k] = v
	}
	out.numbers = make(map[string]int, len(tv.numbers))
	for k, v := range tv.numbers {
		out.numbers[k] = v
	}
	return &out
}

func (tv *srvTestVars) cloneSetVal(key string, val any) *srvTestVars {
	out := tv.clone()
	out.values[key] = val
	return out
}

func (tv *srvTestVars) cloneSetN(key string, n int) *srvTestVars {
	out := tv.clone()
	out.numbers[key] = n
	return out
}

func (tv *srvTestVars) WorkflowID() string { return tv.stringValue("workflow_id") }
func (tv *srvTestVars) WithWorkflowIDNumber(n int) *srvTestVars {
	return tv.cloneSetN("workflow_id", n)
}
func (tv *srvTestVars) RunID() string {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	if v, ok := tv.values["run_id"]; ok {
		return v.(string)
	}
	return ""
}
func (tv *srvTestVars) WithRunID(runID string) *srvTestVars {
	return tv.cloneSetVal("run_id", runID)
}
func (tv *srvTestVars) WorkflowExecution() *commonpb.WorkflowExecution {
	return &commonpb.WorkflowExecution{WorkflowId: tv.WorkflowID(), RunId: tv.RunID()}
}
func (tv *srvTestVars) RequestID() string { return tv.uuidValue("request_id") }
func (tv *srvTestVars) WithRequestID(requestID string) *srvTestVars {
	return tv.cloneSetVal("request_id", requestID)
}
func (tv *srvTestVars) NamespaceName() string { return tv.stringValue("namespace_name") }
func (tv *srvTestVars) WithNamespaceName(namespace string) *srvTestVars {
	return tv.cloneSetVal("namespace_name", namespace)
}
func (tv *srvTestVars) WorkflowType() *commonpb.WorkflowType {
	return &commonpb.WorkflowType{Name: tv.stringValue("workflow_type")}
}
func (tv *srvTestVars) TaskQueue() *taskqueuepb.TaskQueue {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	name := tv.taskQueue
	if v, ok := tv.values["task_queue"]; ok {
		name = v.(string)
	}
	if n, ok := tv.numbers["task_queue"]; ok {
		name = fmt.Sprintf("%s_%d", name, n)
	}
	return &taskqueuepb.TaskQueue{Name: name, Kind: enumspb.TASK_QUEUE_KIND_NORMAL}
}
func (tv *srvTestVars) WithTaskQueue(taskQueue string) *srvTestVars {
	return tv.cloneSetVal("task_queue", taskQueue)
}
func (tv *srvTestVars) WithTaskQueueNumber(n int) *srvTestVars {
	return tv.cloneSetN("task_queue", n)
}
func (tv *srvTestVars) StickyTaskQueue() *taskqueuepb.TaskQueue {
	return &taskqueuepb.TaskQueue{
		Name:       tv.stringValue("sticky_task_queue"),
		Kind:       enumspb.TASK_QUEUE_KIND_STICKY,
		NormalName: tv.TaskQueue().Name,
	}
}
func (tv *srvTestVars) StickyExecutionAttributes(timeout time.Duration) *taskqueuepb.StickyExecutionAttributes {
	return &taskqueuepb.StickyExecutionAttributes{
		WorkerTaskQueue:        tv.StickyTaskQueue(),
		ScheduleToStartTimeout: durationpb.New(timeout),
	}
}
func (tv *srvTestVars) ActivityID() string { return tv.stringValue("activity_id") }
func (tv *srvTestVars) WithActivityIDNumber(n int) *srvTestVars {
	return tv.cloneSetN("activity_id", n)
}
func (tv *srvTestVars) ActivityType() *commonpb.ActivityType {
	return &commonpb.ActivityType{Name: tv.stringValue("activity_type")}
}
func (tv *srvTestVars) MessageID() string { return tv.stringValue("message_id") }
func (tv *srvTestVars) WithMessageIDNumber(n int) *srvTestVars {
	return tv.cloneSetN("message_id", n)
}
func (tv *srvTestVars) UpdateID() string { return tv.stringValue("update_id") }
func (tv *srvTestVars) WithUpdateIDNumber(n int) *srvTestVars {
	return tv.cloneSetN("update_id", n)
}
func (tv *srvTestVars) UpdateRef() *updatepb.UpdateRef {
	return &updatepb.UpdateRef{UpdateId: tv.UpdateID(), WorkflowExecution: tv.WorkflowExecution()}
}
func (tv *srvTestVars) HandlerName() string    { return tv.stringValue("handler_name") }
func (tv *srvTestVars) ClientIdentity() string { return tv.stringValue("client_identity") }
func (tv *srvTestVars) WorkerIdentity() string { return tv.stringValue("worker_identity") }
func (tv *srvTestVars) QueryType() string      { return tv.stringValue("query_type") }
func (tv *srvTestVars) Query() *querypb.WorkflowQuery {
	return &querypb.WorkflowQuery{QueryType: tv.QueryType(), QueryArgs: tv.Any().Payloads()}
}
func (tv *srvTestVars) Any() srvAny {
	return srvAny{testName: tv.testName, testHash: srvTestVarsHash(tv.testName)}
}

type srvAny struct {
	testName string
	testHash uint32
}

// srvTestVarsHash is the testvars test-name hash used in generated numbers.
func srvTestVarsHash(testName string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(testName))
	return h.Sum32()
}

// srvRandInt and srvRandString are testvars' randInt and randString.
func srvRandInt(testHash uint32, hashLen, padLen, randomLen int) int {
	testID := int(testHash) % int(math.Pow10(hashLen))
	pad := int(math.Pow10(padLen + randomLen))
	random := rand.Int() % int(math.Pow10(randomLen))
	return testID*pad + random
}

func srvRandString(n int) string {
	const letterBytes = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, n)
	for i := range b {
		b[i] = letterBytes[rand.Intn(len(letterBytes))]
	}
	return string(b)
}

func (a srvAny) String() string {
	return a.testName + "_any_random_string_" + srvRandString(5)
}

func (a srvAny) Payload() *commonpb.Payload {
	return payload.EncodeString(a.String())
}

func (a srvAny) Payloads() *commonpb.Payloads {
	return payloads.EncodeString(a.String())
}

func (a srvAny) Int() int {
	// This produces number in XXX000YYY format, where XXX is unique for every test and YYY is a random number.
	return srvRandInt(a.testHash, 3, 3, 3)
}

func (a srvAny) Int64() int64 {
	return int64(a.Int())
}

func (a srvAny) EventID() int64 {
	// This produces EventID in XX0YY format, where XX is unique for every test and YY is a random number.
	return int64(srvRandInt(a.testHash, 2, 1, 2))
}

func (a srvAny) RunID() string {
	return srvUUID()
}

func (a srvAny) InfiniteTimeout() *durationpb.Duration { return durationpb.New(10 * time.Hour) }
func (a srvAny) ApplicationFailure() *failurepb.Failure {
	return &failurepb.Failure{
		Message: a.String(),
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type:         a.String(),
			NonRetryable: false,
		}},
	}
}

// --- update workflow helpers ----------------------------------------------------
//
// The server functional base builds update protocol messages with these same
// message-ID and payload conventions (the Go SDK uses them too): the request
// is <update-id>/request, and the worker answers <update-id>/accept,
// <update-id>/complete, or <update-id>/reject.

func srvUnmarshalAny[T proto.Message](t require.TestingT, a *anypb.Any) T {
	if th, ok := t.(interface{ Helper() }); ok {
		th.Helper()
	}
	msg, err := a.UnmarshalNew()
	require.NoError(t, err)
	typed, ok := msg.(T)
	require.True(t, ok, "message is %T, not the requested type", msg)
	return typed
}

func srvUseRunID(tv *srvTestVars, useRunID bool, runID string) *srvTestVars {
	if useRunID {
		return tv.WithRunID(runID)
	}
	return tv
}

func srvProtocolMessageCommand(messageID string) *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_PROTOCOL_MESSAGE,
		Attributes: &commandpb.Command_ProtocolMessageCommandAttributes{
			ProtocolMessageCommandAttributes: &commandpb.ProtocolMessageCommandAttributes{MessageId: messageID},
		},
	}
}

func (s *srvSuite) UpdateAcceptCommands(tv *srvTestVars) []*commandpb.Command {
	return []*commandpb.Command{srvProtocolMessageCommand(tv.MessageID() + "_update-accepted")}
}

func (s *srvSuite) UpdateCompleteCommands(tv *srvTestVars) []*commandpb.Command {
	return []*commandpb.Command{srvProtocolMessageCommand(tv.MessageID() + "_update-completed")}
}

func (s *srvSuite) UpdateAcceptCompleteCommands(tv *srvTestVars) []*commandpb.Command {
	return append(s.UpdateAcceptCommands(tv), s.UpdateCompleteCommands(tv)...)
}

func (s *srvSuite) UpdateRejectCommands(tv *srvTestVars) []*commandpb.Command {
	return []*commandpb.Command{srvProtocolMessageCommand(tv.MessageID() + "_update-rejected")}
}

func srvUpdateProtocolMessage(protocolInstanceID, id string, body proto.Message) *protocolpb.Message {
	packed, err := anypb.New(body)
	if err != nil {
		panic(err)
	}
	return &protocolpb.Message{
		Id:                 id,
		ProtocolInstanceId: protocolInstanceID,
		Body:               packed,
	}
}

func (s *srvSuite) updateRequestFromMessage(t require.TestingT, requestMsg *protocolpb.Message) *updatepb.Request {
	s.t.Helper()
	return srvUnmarshalAny[*updatepb.Request](t, requestMsg.GetBody())
}

// The update message helpers are common/testing/updateutils'.

func (s *srvSuite) UpdateAcceptMessages(tv *srvTestVars, requestMsg *protocolpb.Message) []*protocolpb.Message {
	s.t.Helper()
	updRequest := s.updateRequestFromMessage(s.t, requestMsg)
	return []*protocolpb.Message{srvUpdateProtocolMessage(updRequest.GetMeta().GetUpdateId(), tv.MessageID()+"_update-accepted", &updatepb.Acceptance{
		AcceptedRequestMessageId:         requestMsg.GetId(),
		AcceptedRequestSequencingEventId: requestMsg.GetEventId(),
		AcceptedRequest:                  updRequest,
	})}
}

func (s *srvSuite) UpdateCompleteMessages(tv *srvTestVars, requestMsg *protocolpb.Message) []*protocolpb.Message {
	s.t.Helper()
	updRequest := s.updateRequestFromMessage(s.t, requestMsg)
	return []*protocolpb.Message{srvUpdateProtocolMessage(updRequest.GetMeta().GetUpdateId(), tv.MessageID()+"_update-completed", &updatepb.Response{
		Meta:    updRequest.GetMeta(),
		Outcome: &updatepb.Outcome{Value: &updatepb.Outcome_Success{Success: payloads.EncodeString("success-result-of-" + updRequest.GetMeta().GetUpdateId())}},
	})}
}

func (s *srvSuite) UpdateAcceptCompleteMessages(tv *srvTestVars, requestMsg *protocolpb.Message) []*protocolpb.Message {
	return append(s.UpdateAcceptMessages(tv, requestMsg), s.UpdateCompleteMessages(tv, requestMsg)...)
}

func (s *srvSuite) UpdateRejectMessages(tv *srvTestVars, requestMsg *protocolpb.Message) []*protocolpb.Message {
	s.t.Helper()
	updRequest := s.updateRequestFromMessage(s.t, requestMsg)
	return []*protocolpb.Message{srvUpdateProtocolMessage(updRequest.GetMeta().GetUpdateId(), tv.MessageID()+"_update-rejected", &updatepb.Rejection{
		RejectedRequestMessageId:         requestMsg.GetId(),
		RejectedRequestSequencingEventId: requestMsg.GetEventId(),
		RejectedRequest:                  updRequest,
		Failure: &failurepb.Failure{
			Message:     "rejection-of-" + updRequest.GetMeta().GetUpdateId(),
			FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{}},
		},
	})}
}

type srvUpdateResponseErr struct {
	response *workflowservice.UpdateWorkflowExecutionResponse
	err      error
}

func (s *srvSuite) startWorkflowRequest(tv *srvTestVars) *workflowservice.StartWorkflowExecutionRequest {
	return &workflowservice.StartWorkflowExecutionRequest{
		RequestId:    tv.Any().String(),
		Namespace:    s.Namespace().String(),
		WorkflowId:   tv.WorkflowID(),
		WorkflowType: tv.WorkflowType(),
		TaskQueue:    tv.TaskQueue(),
	}
}

func (s *srvSuite) startWorkflow(tv *srvTestVars) string {
	s.t.Helper()
	startResp, err := s.FrontendClient().StartWorkflowExecution(testcore.NewContext(), s.startWorkflowRequest(tv))
	s.NoError(err)
	return startResp.GetRunId()
}

func (s *srvSuite) updateWorkflowRequest(tv *srvTestVars, waitPolicy *updatepb.WaitPolicy) *workflowservice.UpdateWorkflowExecutionRequest {
	return &workflowservice.UpdateWorkflowExecutionRequest{
		Namespace:         s.Namespace().String(),
		WorkflowExecution: tv.WorkflowExecution(),
		WaitPolicy:        waitPolicy,
		Request: &updatepb.Request{
			Meta: &updatepb.Meta{UpdateId: tv.UpdateID()},
			Input: &updatepb.Input{
				Name: tv.HandlerName(),
				Args: payloads.EncodeString("args-value-of-" + tv.UpdateID()),
			},
		},
	}
}

func (s *srvSuite) waitUpdateAdmitted(tv *srvTestVars) {
	s.t.Helper()
	require.EventuallyWithT(s.t, func(collect *assert.CollectT) {
		pollResp, pollErr := s.FrontendClient().PollWorkflowExecutionUpdate(testcore.NewContext(), &workflowservice.PollWorkflowExecutionUpdateRequest{
			Namespace:  s.Namespace().String(),
			UpdateRef:  tv.UpdateRef(),
			WaitPolicy: &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_UNSPECIFIED},
		})
		require.NoError(collect, pollErr)
		require.GreaterOrEqual(collect, pollResp.GetStage(), enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ADMITTED)
	}, 5*time.Second, 10*time.Millisecond, "update %s did not reach Admitted stage", tv.UpdateID())
}

func (s *srvSuite) sendUpdateInternal(ctx context.Context, tv *srvTestVars, waitPolicy *updatepb.WaitPolicy, requireNoError bool) <-chan srvUpdateResponseErr {
	s.t.Helper()
	updateResultCh := make(chan srvUpdateResponseErr)
	s.updates.Add(1)
	go func() {
		updateResp, updateErr := s.FrontendClient().UpdateWorkflowExecution(ctx, s.updateWorkflowRequest(tv, waitPolicy))
		s.updates.Done()
		// It is important to do assert here (before writing to channel which doesn't have readers yet)
		// to fail fast without trying to process update in wtHandler.
		if requireNoError {
			require.NoError(s.T(), updateErr)
		}
		updateResultCh <- srvUpdateResponseErr{response: updateResp, err: updateErr}
	}()
	s.waitUpdateAdmitted(tv)
	return updateResultCh
}

func (s *srvSuite) sendUpdateNoErrorInternal(tv *srvTestVars, waitPolicy *updatepb.WaitPolicy) <-chan *workflowservice.UpdateWorkflowExecutionResponse {
	s.t.Helper()
	retCh := make(chan *workflowservice.UpdateWorkflowExecutionResponse)
	syncCh := make(chan struct{})
	go func() {
		urCh := s.sendUpdateInternal(testcore.NewContext(), tv, waitPolicy, true)
		// Unblock return only after the server admits update.
		syncCh <- struct{}{}
		// Unblocked when an update result is ready.
		retCh <- (<-urCh).response
	}()
	<-syncCh
	return retCh
}

func (s *srvSuite) sendUpdate(ctx context.Context, tv *srvTestVars) <-chan srvUpdateResponseErr {
	s.t.Helper()
	return s.sendUpdateInternal(ctx, tv, nil, false)
}

func (s *srvSuite) sendUpdateNoError(tv *srvTestVars) <-chan *workflowservice.UpdateWorkflowExecutionResponse {
	s.t.Helper()
	return s.sendUpdateNoErrorInternal(tv, nil)
}

func (s *srvSuite) sendUpdateNoErrorWaitPolicyAccepted(tv *srvTestVars) <-chan *workflowservice.UpdateWorkflowExecutionResponse {
	s.t.Helper()
	return s.sendUpdateNoErrorInternal(tv, &updatepb.WaitPolicy{LifecycleStage: enumspb.UPDATE_WORKFLOW_EXECUTION_LIFECYCLE_STAGE_ACCEPTED})
}

// pollUpdate is the update suite base's PollWorkflowExecutionUpdate call.
func (s *srvSuite) pollUpdate(tv *srvTestVars, waitPolicy *updatepb.WaitPolicy) (*workflowservice.PollWorkflowExecutionUpdateResponse, error) {
	s.t.Helper()
	return s.FrontendClient().PollWorkflowExecutionUpdate(testcore.NewContext(), &workflowservice.PollWorkflowExecutionUpdateRequest{
		Namespace: s.Namespace().String(),
		UpdateRef: &updatepb.UpdateRef{
			WorkflowExecution: tv.WorkflowExecution(),
			UpdateId:          tv.UpdateID(),
		},
		WaitPolicy: waitPolicy,
	})
}

// --- TaskPoller subset ---------------------------------------------------------

type srvWorkflowTaskHandler func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*commandpb.Command, error)
type srvActivityTaskHandler func(task *workflowservice.PollActivityTaskQueueResponse) (*commonpb.Payloads, bool, error)
type srvQueryHandler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*commonpb.Payloads, error)
type srvMessageHandler func(task *workflowservice.PollWorkflowTaskQueueResponse) ([]*protocolpb.Message, error)

type srvTaskPoller struct {
	Client                       workflowservice.WorkflowServiceClient
	Namespace                    string
	TaskQueue                    *taskqueuepb.TaskQueue
	StickyTaskQueue              *taskqueuepb.TaskQueue
	StickyScheduleToStartTimeout time.Duration
	Identity                     string
	WorkflowTaskHandler          srvWorkflowTaskHandler
	ActivityTaskHandler          srvActivityTaskHandler
	QueryHandler                 srvQueryHandler
	MessageHandler               srvMessageHandler
	Logger                       srvLoggerShim
	T                            *testing.T
}

type srvPollWorkflowTaskOptions struct {
	DumpHistory          bool
	DumpCommands         bool
	DropTask             bool
	PollSticky           bool
	RespondSticky        bool
	ExpectedAttemptCount int
	Retries              int
	ForceNewWorkflowTask bool
	QueryResult          *querypb.WorkflowQueryResult
}

type srvPollWorkflowTaskOptionFunc func(*srvPollWorkflowTaskOptions)

type srvPollWorkflowTaskResponse struct {
	IsQueryTask bool
	NewTask     *workflowservice.RespondWorkflowTaskCompletedResponse
}

var errSrvNoTasks = errors.New("no tasks")

func srvDefaultPollWorkflowTaskOptions() srvPollWorkflowTaskOptions {
	return srvPollWorkflowTaskOptions{
		DumpHistory:          false,
		DumpCommands:         true,
		DropTask:             false,
		PollSticky:           false,
		RespondSticky:        false,
		ExpectedAttemptCount: 1,
		Retries:              5,
		ForceNewWorkflowTask: false,
		QueryResult:          nil,
	}
}

func srvPollCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), srvPollTimeout)
}

func srvIsPollTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded || err.Error() == "context deadline exceeded" || strings.Contains(err.Error(), "RST_STREAM with error code: CANCEL") || status.Code(err) == codes.Canceled
}

func (p *srvTaskPoller) PollAndProcessWorkflowTask(funcs ...srvPollWorkflowTaskOptionFunc) (res srvPollWorkflowTaskResponse, err error) {
	opts := srvDefaultPollWorkflowTaskOptions()
	for _, f := range funcs {
		f(&opts)
	}
	return p.PollAndProcessWorkflowTaskWithOptions(&opts)
}

func (p *srvTaskPoller) pollWorkflowTask(taskQueue *taskqueuepb.TaskQueue) (*workflowservice.PollWorkflowTaskQueueResponse, []*historypb.HistoryEvent, error) {
	ctx, cancel := srvPollCtx()
	defer cancel()
	response, err := p.Client.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
		Namespace: p.Namespace,
		TaskQueue: taskQueue,
		Identity:  p.Identity,
	})
	if err != nil {
		if srvIsPollTimeout(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if response == nil || len(response.TaskToken) == 0 {
		return nil, nil, nil
	}

	var events []*historypb.HistoryEvent
	if response.Query == nil || taskQueue.GetKind() != enumspb.TASK_QUEUE_KIND_STICKY {
		history := response.History
		if history == nil {
			return nil, nil, errors.New("history is nil")
		}
		events = history.Events
		if len(events) == 0 {
			return nil, nil, errors.New("history events are empty")
		}

		nextPageToken := response.NextPageToken
		for nextPageToken != nil {
			resp, err := p.Client.GetWorkflowExecutionHistory(testcore.NewContext(), &workflowservice.GetWorkflowExecutionHistoryRequest{
				Namespace:     p.Namespace,
				Execution:     response.WorkflowExecution,
				NextPageToken: nextPageToken,
			})
			if err != nil {
				return nil, nil, err
			}
			events = append(events, resp.History.Events...)
			nextPageToken = resp.NextPageToken
		}
	}
	return response, events, nil
}

func (p *srvTaskPoller) PollAndProcessWorkflowTaskWithOptions(opts *srvPollWorkflowTaskOptions) (res srvPollWorkflowTaskResponse, err error) {
	for attempt := 1; attempt <= opts.Retries; attempt++ {
		taskQueue := p.TaskQueue
		if opts.PollSticky {
			taskQueue = p.StickyTaskQueue
		}

		response, events, err := p.pollWorkflowTask(taskQueue)
		if err != nil {
			return srvPollWorkflowTaskResponse{}, err
		}
		if response == nil {
			continue
		}

		if opts.DropTask {
			return srvPollWorkflowTaskResponse{}, nil
		}

		if opts.DumpHistory {
			fmt.Print(newSrvHistoryRequire(p.T).formatHistoryEvents(events, false), "\n")
		}

		if response.Query != nil {
			blob, err := p.QueryHandler(response)
			completeRequest := &workflowservice.RespondQueryTaskCompletedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
			}
			if err != nil {
				completeRequest.CompletedType = enumspb.QUERY_RESULT_TYPE_FAILED
				completeRequest.ErrorMessage = err.Error()
			} else {
				completeRequest.CompletedType = enumspb.QUERY_RESULT_TYPE_ANSWERED
				completeRequest.QueryResult = blob
			}
			_, err = p.Client.RespondQueryTaskCompleted(testcore.NewContext(), completeRequest)
			return srvPollWorkflowTaskResponse{IsQueryTask: true}, err
		}

		var workerToServerMessages []*protocolpb.Message
		if p.MessageHandler != nil {
			workerToServerMessages, err = p.MessageHandler(response)
			if err != nil {
				_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
					Namespace: p.Namespace,
					TaskToken: response.TaskToken,
					Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
					Failure:   srvNewApplicationFailure(err, false, nil),
					Identity:  p.Identity,
				})
				return srvPollWorkflowTaskResponse{}, err
			}
		}

		var lastWorkflowTaskScheduleEvent *historypb.HistoryEvent
		for _, e := range events {
			if e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED {
				lastWorkflowTaskScheduleEvent = e
			}
		}
		if lastWorkflowTaskScheduleEvent != nil && opts.ExpectedAttemptCount > 1 {
			require.Equal(p.T, opts.ExpectedAttemptCount, int(lastWorkflowTaskScheduleEvent.GetWorkflowTaskScheduledEventAttributes().GetAttempt()))
		}

		commands, err := p.WorkflowTaskHandler(response)
		if err != nil {
			_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
				Failure:   srvNewApplicationFailure(err, false, nil),
				Identity:  p.Identity,
			})
			return srvPollWorkflowTaskResponse{}, err
		}

		request := &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace:                  p.Namespace,
			TaskToken:                  response.TaskToken,
			Identity:                   p.Identity,
			Commands:                   commands,
			Messages:                   workerToServerMessages,
			ReturnNewWorkflowTask:      true,
			ForceCreateNewWorkflowTask: opts.ForceNewWorkflowTask,
			QueryResults:               srvQueryResults(response.GetQueries(), opts.QueryResult),
		}
		if opts.RespondSticky {
			request.StickyAttributes = &taskqueuepb.StickyExecutionAttributes{
				WorkerTaskQueue:        p.StickyTaskQueue,
				ScheduleToStartTimeout: durationpb.New(p.StickyScheduleToStartTimeout),
			}
		}
		newTask, err := p.Client.RespondWorkflowTaskCompleted(testcore.NewContext(), request)
		return srvPollWorkflowTaskResponse{NewTask: newTask}, err
	}

	return srvPollWorkflowTaskResponse{}, errSrvNoTasks
}

// HandlePartialWorkflowTask handles a workflow task returned in a completion
// response, as the server's testcore.TaskPoller does for sticky tasks.
func (p *srvTaskPoller) HandlePartialWorkflowTask(response *workflowservice.PollWorkflowTaskQueueResponse, forceCreateNewWorkflowTask bool) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	if response == nil || len(response.TaskToken) == 0 {
		return nil, nil
	}

	history := response.History
	if history == nil {
		return nil, errors.New("history is nil")
	}
	events := history.Events
	if len(events) == 0 {
		return nil, errors.New("history events are empty")
	}

	var workerToServerMessages []*protocolpb.Message
	var err error
	if p.MessageHandler != nil {
		workerToServerMessages, err = p.MessageHandler(response)
		if err != nil {
			_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
				Failure:   srvNewApplicationFailure(err, false, nil),
				Identity:  p.Identity,
			})
			return nil, err
		}
	}

	commands, err := p.WorkflowTaskHandler(response)
	if err != nil {
		_, err = p.Client.RespondWorkflowTaskFailed(testcore.NewContext(), &workflowservice.RespondWorkflowTaskFailedRequest{
			Namespace: p.Namespace,
			TaskToken: response.TaskToken,
			Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
			Failure:   srvNewApplicationFailure(err, false, nil),
			Identity:  p.Identity,
		})
		return nil, err
	}

	newTask, err := p.Client.RespondWorkflowTaskCompleted(testcore.NewContext(), &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: p.Namespace,
		TaskToken: response.TaskToken,
		Identity:  p.Identity,
		Commands:  commands,
		Messages:  workerToServerMessages,
		StickyAttributes: &taskqueuepb.StickyExecutionAttributes{
			WorkerTaskQueue:        p.StickyTaskQueue,
			ScheduleToStartTimeout: durationpb.New(p.StickyScheduleToStartTimeout),
		},
		ReturnNewWorkflowTask:      true,
		ForceCreateNewWorkflowTask: forceCreateNewWorkflowTask,
	})
	return newTask, err
}

func (p *srvTaskPoller) PollAndProcessActivityTask(dropTask bool) error {
	for attempt := 1; attempt <= 5; attempt++ {
		ctx, cancel := srvPollCtx()
		response, err := p.Client.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
			Namespace: p.Namespace,
			TaskQueue: p.TaskQueue,
			Identity:  p.Identity,
		})
		cancel()
		if err != nil {
			if srvIsPollTimeout(err) {
				continue
			}
			return err
		}
		if response == nil || len(response.TaskToken) == 0 {
			continue
		}
		if dropTask {
			return nil
		}

		result, cancelActivity, err2 := p.ActivityTaskHandler(response)
		if cancelActivity {
			_, err := p.Client.RespondActivityTaskCanceled(testcore.NewContext(), &workflowservice.RespondActivityTaskCanceledRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Details:   payloads.EncodeString("details"),
				Identity:  p.Identity,
			})
			return err
		}
		if err2 != nil {
			_, err := p.Client.RespondActivityTaskFailed(testcore.NewContext(), &workflowservice.RespondActivityTaskFailedRequest{
				Namespace: p.Namespace,
				TaskToken: response.TaskToken,
				Failure:   srvNewApplicationFailure(err2, false, nil),
				Identity:  p.Identity,
			})
			return err
		}
		_, err = p.Client.RespondActivityTaskCompleted(testcore.NewContext(), &workflowservice.RespondActivityTaskCompletedRequest{
			Namespace: p.Namespace,
			TaskToken: response.TaskToken,
			Identity:  p.Identity,
			Result:    result,
		})
		return err
	}
	return errSrvNoTasks
}

// PollAndProcessActivityTaskWithID is PollAndProcessActivityTask using the
// RespondActivityTask...ById RPCs, as the server's testcore.TaskPoller does.
func (p *srvTaskPoller) PollAndProcessActivityTaskWithID(dropTask bool) error {
	for attempt := 1; attempt <= 5; attempt++ {
		ctx, cancel := srvPollCtx()
		response, err := p.Client.PollActivityTaskQueue(ctx, &workflowservice.PollActivityTaskQueueRequest{
			Namespace: p.Namespace,
			TaskQueue: p.TaskQueue,
			Identity:  p.Identity,
		})
		cancel()
		if err != nil {
			if srvIsPollTimeout(err) {
				continue
			}
			return err
		}
		if response == nil || len(response.TaskToken) == 0 {
			return nil
		}
		if response.GetActivityId() == "" {
			return nil
		}
		if dropTask {
			return nil
		}

		result, cancelActivity, err2 := p.ActivityTaskHandler(response)
		if cancelActivity {
			_, err := p.Client.RespondActivityTaskCanceledById(testcore.NewContext(), &workflowservice.RespondActivityTaskCanceledByIdRequest{
				Namespace:  p.Namespace,
				WorkflowId: response.WorkflowExecution.GetWorkflowId(),
				RunId:      response.WorkflowExecution.GetRunId(),
				ActivityId: response.GetActivityId(),
				Details:    payloads.EncodeString("details"),
				Identity:   p.Identity,
			})
			return err
		}
		if err2 != nil {
			_, err := p.Client.RespondActivityTaskFailedById(testcore.NewContext(), &workflowservice.RespondActivityTaskFailedByIdRequest{
				Namespace:  p.Namespace,
				WorkflowId: response.WorkflowExecution.GetWorkflowId(),
				RunId:      response.WorkflowExecution.GetRunId(),
				ActivityId: response.GetActivityId(),
				Failure:    srvNewApplicationFailure(err2, false, nil),
				Identity:   p.Identity,
			})
			return err
		}
		_, err = p.Client.RespondActivityTaskCompletedById(testcore.NewContext(), &workflowservice.RespondActivityTaskCompletedByIdRequest{
			Namespace:  p.Namespace,
			WorkflowId: response.WorkflowExecution.GetWorkflowId(),
			RunId:      response.WorkflowExecution.GetRunId(),
			ActivityId: response.GetActivityId(),
			Identity:   p.Identity,
			Result:     result,
		})
		return err
	}
	return errSrvNoTasks
}

func srvQueryResults(queries map[string]*querypb.WorkflowQuery, queryResult *querypb.WorkflowQueryResult) map[string]*querypb.WorkflowQueryResult {
	result := make(map[string]*querypb.WorkflowQueryResult)
	for k := range queries {
		result[k] = queryResult
	}
	return result
}

func srvNewApplicationFailure(err error, nonRetryable bool, details *commonpb.Payloads) *failurepb.Failure {
	var applicationErr *temporal.ApplicationError
	if errors.As(err, &applicationErr) {
		nonRetryable = applicationErr.NonRetryable()
	}
	return &failurepb.Failure{
		Message: err.Error(),
		Source:  "Functional Tests",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Type:         srvErrorType(err),
			NonRetryable: nonRetryable,
			Details:      details,
		}},
	}
}

func srvErrorType(err error) string {
	var typ reflect.Type
	for typ = reflect.TypeOf(err); typ.Kind() == reflect.Pointer; typ = typ.Elem() {
	}
	return typ.Name()
}

// --- small subset of common/testing/taskpoller -------------------------------

var errSrvNoWorkflowTaskAvailable = errors.New("taskpoller test helper timed out while waiting for the PollWorkflowTaskQueue API response, meaning no workflow task was ever created")
var errSrvNoActivityTaskAvailable = errors.New("taskpoller test helper timed out while waiting for the PollActivityTaskQueue API response, meaning no activity task was ever created")

var taskpoller = srvTaskpollerShim{
	NoWorkflowTaskAvailable: errSrvNoWorkflowTaskAvailable,
	NoActivityTaskAvailable: errSrvNoActivityTaskAvailable,
}

type srvTaskpollerShim struct {
	NoWorkflowTaskAvailable error
	NoActivityTaskAvailable error
}

// DrainWorkflowTask returns an empty RespondWorkflowTaskCompletedRequest.
func (srvTaskpollerShim) DrainWorkflowTask(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error) {
	return &workflowservice.RespondWorkflowTaskCompletedRequest{}, nil
}

// CompleteActivityTask returns a RespondActivityTaskCompletedRequest with an
// auto-generated Result from tv.Any().Payloads().
func (srvTaskpollerShim) CompleteActivityTask(tv *srvTestVars) func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error) {
	return func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error) {
		return &workflowservice.RespondActivityTaskCompletedRequest{Result: tv.Any().Payloads()}, nil
	}
}

type srvTaskpollerOptions struct {
	tv      *srvTestVars
	timeout time.Duration
	ctx     context.Context
}

type srvTaskpollerOptionFunc func(*srvTaskpollerOptions)

// WithTimeout is the server taskpoller's per-call timeout, capped at this
// harness's poll timeout so a missing task fails instead of hanging.
func (srvTaskpollerShim) WithTimeout(timeout time.Duration) srvTaskpollerOptionFunc {
	return func(o *srvTaskpollerOptions) {
		if timeout < o.timeout {
			o.timeout = timeout
		}
	}
}

func (srvTaskpollerShim) WithContext(ctx context.Context) srvTaskpollerOptionFunc {
	return func(o *srvTaskpollerOptions) { o.ctx = ctx }
}

func srvNewTaskpollerOptions(tv *srvTestVars, opts []srvTaskpollerOptionFunc) *srvTaskpollerOptions {
	res := &srvTaskpollerOptions{tv: tv, timeout: srvPollTimeout}
	for _, f := range opts {
		f(res)
	}
	return res
}

func srvTaskpollerContext(opts *srvTaskpollerOptions) (context.Context, context.CancelFunc) {
	if opts.ctx != nil {
		return context.WithTimeout(opts.ctx, opts.timeout)
	}
	return context.WithTimeout(context.Background(), opts.timeout)
}

type srvModernTaskPoller struct {
	t         *testing.T
	client    workflowservice.WorkflowServiceClient
	namespace string
}

// The spelling above is kept out of the exported surface; this alias is the
// actual workflow half of the poller.
type srvWorkflowTaskPoller struct {
	*srvModernTaskPoller
	pollWorkflowTaskRequest *workflowservice.PollWorkflowTaskQueueRequest
}

type srvActivityTaskPoller struct {
	*srvModernTaskPoller
	pollActivityTaskRequest *workflowservice.PollActivityTaskQueueRequest
}

func (s *srvSuite) TaskPoller() *srvModernTaskPoller {
	return &srvModernTaskPoller{t: s.t, client: s.FrontendClient(), namespace: s.Namespace().String()}
}

func (p *srvModernTaskPoller) PollWorkflowTask(req *workflowservice.PollWorkflowTaskQueueRequest) *srvWorkflowTaskPoller {
	return &srvWorkflowTaskPoller{srvModernTaskPoller: p, pollWorkflowTaskRequest: req}
}

func (p *srvModernTaskPoller) PollActivityTask(req *workflowservice.PollActivityTaskQueueRequest) *srvActivityTaskPoller {
	return &srvActivityTaskPoller{srvModernTaskPoller: p, pollActivityTaskRequest: req}
}

func (p *srvModernTaskPoller) PollAndHandleWorkflowTask(
	tv *srvTestVars,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	return p.PollWorkflowTask(&workflowservice.PollWorkflowTaskQueueRequest{}).HandleTask(tv, handler, opts...)
}

// HandleWorkflowTask invokes handler with a workflow task the test already
// has (usually one returned in RespondWorkflowTaskCompletedResponse).
func (p *srvModernTaskPoller) HandleWorkflowTask(
	tv *srvTestVars,
	task *workflowservice.PollWorkflowTaskQueueResponse,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	p.t.Helper()
	options := srvNewTaskpollerOptions(tv, opts)
	ctx, cancel := srvTaskpollerContext(options)
	defer cancel()
	wp := srvWorkflowTaskPoller{srvModernTaskPoller: p}
	return wp.handleTask(ctx, options, task, handler)
}

func (p *srvWorkflowTaskPoller) HandleTask(
	tv *srvTestVars,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	p.t.Helper()
	options := srvNewTaskpollerOptions(tv, opts)
	ctx, cancel := srvTaskpollerContext(options)
	defer cancel()
	return p.pollAndHandleTask(ctx, options, handler)
}

func (p *srvWorkflowTaskPoller) pollTask(ctx context.Context, opts *srvTaskpollerOptions) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
	p.t.Helper()
	req := &workflowservice.PollWorkflowTaskQueueRequest{}
	if p.pollWorkflowTaskRequest != nil {
		req = proto.Clone(p.pollWorkflowTaskRequest).(*workflowservice.PollWorkflowTaskQueueRequest)
	}
	if req.Namespace == "" {
		req.Namespace = p.namespace
	}
	if req.TaskQueue == nil {
		req.TaskQueue = opts.tv.TaskQueue()
	}
	if req.Identity == "" {
		req.Identity = opts.tv.WorkerIdentity()
	}
	resp, err := p.client.PollWorkflowTaskQueue(ctx, req)
	if err != nil {
		if srvIsPollTimeout(err) {
			return nil, errSrvNoWorkflowTaskAvailable
		}
		return nil, err
	}
	if resp == nil || len(resp.TaskToken) == 0 {
		return nil, errSrvNoWorkflowTaskAvailable
	}

	history := resp.History
	if history == nil {
		return nil, errors.New("history is nil")
	}
	events := history.Events
	if len(events) == 0 && req.TaskQueue.GetKind() != enumspb.TASK_QUEUE_KIND_STICKY {
		return nil, errors.New("history events are empty")
	}
	nextPageToken := resp.NextPageToken
	for nextPageToken != nil {
		resp, err := p.client.GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace:     p.namespace,
			Execution:     resp.WorkflowExecution,
			NextPageToken: nextPageToken,
		})
		if err != nil {
			return nil, err
		}
		events = append(events, resp.History.Events...)
		nextPageToken = resp.NextPageToken
	}
	return resp, nil
}

func (p *srvWorkflowTaskPoller) pollAndHandleTask(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error),
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	p.t.Helper()
	task, err := p.pollTask(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to poll workflow task: %w", err)
	}
	return p.handleTask(ctx, opts, task, handler)
}

func (p *srvWorkflowTaskPoller) handleTask(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	task *workflowservice.PollWorkflowTaskQueueResponse,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondWorkflowTaskCompletedRequest, error),
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	p.t.Helper()
	reply, handlerErr := handler(task)
	if handlerErr != nil {
		return nil, p.respondTaskFailed(ctx, opts, task.TaskToken, handlerErr)
	}
	return p.respondTaskCompleted(ctx, opts, task, reply)
}

func (p *srvWorkflowTaskPoller) respondTaskCompleted(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	task *workflowservice.PollWorkflowTaskQueueResponse,
	reply *workflowservice.RespondWorkflowTaskCompletedRequest,
) (*workflowservice.RespondWorkflowTaskCompletedResponse, error) {
	p.t.Helper()
	if reply == nil {
		return nil, errors.New("missing RespondWorkflowTaskCompletedRequest return")
	}
	if reply.Namespace == "" {
		reply.Namespace = p.namespace
	}
	if len(reply.TaskToken) == 0 {
		reply.TaskToken = task.TaskToken
	}
	if reply.Identity == "" {
		reply.Identity = opts.tv.WorkerIdentity()
	}
	return p.client.RespondWorkflowTaskCompleted(ctx, reply)
}

func (p *srvWorkflowTaskPoller) respondTaskFailed(ctx context.Context, opts *srvTaskpollerOptions, taskToken []byte, taskErr error) error {
	p.t.Helper()
	_, err := p.client.RespondWorkflowTaskFailed(ctx, &workflowservice.RespondWorkflowTaskFailedRequest{
		Namespace: p.namespace,
		TaskToken: taskToken,
		Cause:     enumspb.WORKFLOW_TASK_FAILED_CAUSE_WORKFLOW_WORKER_UNHANDLED_FAILURE,
		Failure:   temporal.GetDefaultFailureConverter().ErrorToFailure(taskErr),
		Identity:  opts.tv.WorkerIdentity(),
	})
	return err
}

func (p *srvWorkflowTaskPoller) HandleLegacyQuery(
	tv *srvTestVars,
	handler func(task *workflowservice.PollWorkflowTaskQueueResponse) (*workflowservice.RespondQueryTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
	p.t.Helper()
	options := srvNewTaskpollerOptions(tv, opts)
	ctx, cancel := srvTaskpollerContext(options)
	defer cancel()
	task, err := p.pollTask(ctx, options)
	if err != nil {
		return nil, err
	}
	reply, handlerErr := handler(task)
	return p.respondQueryTaskCompleted(ctx, task, reply, handlerErr)
}

func (p *srvWorkflowTaskPoller) respondQueryTaskCompleted(
	ctx context.Context,
	task *workflowservice.PollWorkflowTaskQueueResponse,
	reply *workflowservice.RespondQueryTaskCompletedRequest,
	handlerErr error,
) (*workflowservice.RespondQueryTaskCompletedResponse, error) {
	p.t.Helper()
	if task == nil {
		return nil, errors.New("missing PollWorkflowTaskQueueResponse")
	}
	if task.Query == nil {
		return nil, errors.New("missing Legacy Query in PollWorkflowTaskQueueResponse")
	}
	if reply == nil {
		return nil, errors.New("missing RespondQueryTaskCompletedRequest")
	}
	if reply.Namespace == "" {
		reply.Namespace = p.namespace
	}
	if len(reply.TaskToken) == 0 {
		reply.TaskToken = task.TaskToken
	}
	if handlerErr != nil {
		reply.ErrorMessage = handlerErr.Error()
		reply.Failure = &failurepb.Failure{Message: handlerErr.Error()}
		reply.CompletedType = enumspb.QUERY_RESULT_TYPE_FAILED
	} else {
		reply.CompletedType = enumspb.QUERY_RESULT_TYPE_ANSWERED
		if reply.QueryResult == nil {
			reply.QueryResult = payloads.EncodeString("query-result")
		}
	}
	return p.client.RespondQueryTaskCompleted(ctx, reply)
}

func (p *srvModernTaskPoller) PollAndHandleActivityTask(
	tv *srvTestVars,
	handler func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	return p.PollActivityTask(&workflowservice.PollActivityTaskQueueRequest{}).HandleTask(tv, handler, opts...)
}

// HandleActivityTask invokes handler with an activity task the test already has.
func (p *srvModernTaskPoller) HandleActivityTask(
	tv *srvTestVars,
	task *workflowservice.PollActivityTaskQueueResponse,
	handler func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	p.t.Helper()
	options := srvNewTaskpollerOptions(tv, opts)
	ctx, cancel := srvTaskpollerContext(options)
	defer cancel()
	ap := srvActivityTaskPoller{srvModernTaskPoller: p}
	return ap.handleTask(ctx, options, task, handler)
}

func (p *srvActivityTaskPoller) HandleTask(
	tv *srvTestVars,
	handler func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error),
	opts ...srvTaskpollerOptionFunc,
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	p.t.Helper()
	options := srvNewTaskpollerOptions(tv, opts)
	ctx, cancel := srvTaskpollerContext(options)
	defer cancel()
	return p.pollAndHandleTask(ctx, options, handler)
}

func (p *srvActivityTaskPoller) pollTask(ctx context.Context, opts *srvTaskpollerOptions) (*workflowservice.PollActivityTaskQueueResponse, error) {
	p.t.Helper()
	req := &workflowservice.PollActivityTaskQueueRequest{}
	if p.pollActivityTaskRequest != nil {
		req = proto.Clone(p.pollActivityTaskRequest).(*workflowservice.PollActivityTaskQueueRequest)
	}
	if req.Namespace == "" {
		req.Namespace = p.namespace
	}
	if req.TaskQueue == nil {
		req.TaskQueue = opts.tv.TaskQueue()
	}
	if req.Identity == "" {
		req.Identity = opts.tv.WorkerIdentity()
	}
	resp, err := p.client.PollActivityTaskQueue(ctx, req)
	if err != nil {
		if srvIsPollTimeout(err) {
			return nil, errSrvNoActivityTaskAvailable
		}
		return nil, err
	}
	if resp == nil || len(resp.TaskToken) == 0 {
		return nil, errSrvNoActivityTaskAvailable
	}
	return resp, nil
}

func (p *srvActivityTaskPoller) pollAndHandleTask(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	handler func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error),
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	p.t.Helper()
	task, err := p.pollTask(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to poll activity task: %w", err)
	}
	return p.handleTask(ctx, opts, task, handler)
}

func (p *srvActivityTaskPoller) handleTask(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	task *workflowservice.PollActivityTaskQueueResponse,
	handler func(task *workflowservice.PollActivityTaskQueueResponse) (*workflowservice.RespondActivityTaskCompletedRequest, error),
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	p.t.Helper()
	reply, handlerErr := handler(task)
	if handlerErr != nil {
		return nil, p.respondTaskFailed(ctx, opts, task, handlerErr)
	}
	return p.respondTaskCompleted(ctx, opts, task, reply)
}

func (p *srvActivityTaskPoller) respondTaskCompleted(
	ctx context.Context,
	opts *srvTaskpollerOptions,
	task *workflowservice.PollActivityTaskQueueResponse,
	reply *workflowservice.RespondActivityTaskCompletedRequest,
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	p.t.Helper()
	if reply == nil {
		return nil, errors.New("missing RespondActivityTaskCompletedRequest return")
	}
	if reply.Namespace == "" {
		reply.Namespace = p.namespace
	}
	if len(reply.TaskToken) == 0 {
		reply.TaskToken = task.TaskToken
	}
	if reply.Identity == "" {
		reply.Identity = opts.tv.WorkerIdentity()
	}
	return p.client.RespondActivityTaskCompleted(ctx, reply)
}

func (p *srvActivityTaskPoller) respondTaskFailed(ctx context.Context, opts *srvTaskpollerOptions, task *workflowservice.PollActivityTaskQueueResponse, taskErr error) error {
	p.t.Helper()
	_, err := p.client.RespondActivityTaskFailed(ctx, &workflowservice.RespondActivityTaskFailedRequest{
		Namespace: p.namespace,
		TaskToken: task.TaskToken,
		Failure:   temporal.GetDefaultFailureConverter().ErrorToFailure(taskErr),
		Identity:  opts.tv.WorkerIdentity(),
	})
	return err
}

// --- compact history assertions (adapted from go.temporal.io/server, MIT) ----

type srvHistoryRequire struct {
	t require.TestingT
}

var (
	srvPublicRgx   = regexp.MustCompile("^[A-Z]")
	srvTypeOfBytes = reflect.TypeOf([]byte(nil))
)

func newSrvHistoryRequire(t require.TestingT) srvHistoryRequire {
	return srvHistoryRequire{t: t}
}

func (h srvHistoryRequire) WaitForHistoryEvents(expectedHistory string, actualHistoryEventsReader func() []*historypb.HistoryEvent, waitFor time.Duration, tick time.Duration) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistory)
	var actualHistoryEvents []*historypb.HistoryEvent
	require.EventuallyWithT(h.t, func(t *assert.CollectT) {
		actualHistoryEvents = actualHistoryEventsReader()
		require.Equalf(t, len(expectedHistoryEvents), len(actualHistoryEvents),
			"Length of expected(%d) and actual(%d) histories is not equal - actual history: \n%v",
			len(expectedHistoryEvents), len(actualHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	}, waitFor, tick)
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) WaitForHistoryEventsSuffix(expectedHistorySuffix string, actualHistoryEventsReader func() []*historypb.HistoryEvent, waitFor time.Duration, tick time.Duration) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistorySuffix)
	expectedCompactHistory := h.formatHistoryEvents(expectedHistoryEvents, true)
	var actualHistoryEvents []*historypb.HistoryEvent
	require.EventuallyWithT(h.t, func(t *assert.CollectT) {
		actualHistoryEvents = actualHistoryEventsReader()
		require.GreaterOrEqualf(t, len(actualHistoryEvents), len(expectedHistoryEvents),
			"Length of actual history(%d) must be greater or equal to the length of expected history suffix(%d) - actual history: \n%v",
			len(actualHistoryEvents), len(expectedHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
		actualHistoryEvents = actualHistoryEvents[len(actualHistoryEvents)-len(expectedHistoryEvents):]
		actualHistoryEvents = h.sanitizeActualHistoryEventsForEquals(expectedHistoryEvents, actualHistoryEvents)
		actualCompactHistory := h.formatHistoryEvents(actualHistoryEvents, true)
		require.Equalf(t, expectedCompactHistory, actualCompactHistory,
			"Expected history suffix is not found in actual history. Expected suffix:\n%s\nLast actual:\n%s",
			expectedCompactHistory, actualCompactHistory)
	}, waitFor, tick)
	h.equalHistoryEventsAttributes(expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) EqualHistoryEvents(expectedHistory string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistory)
	require.Equalf(h.t, len(expectedHistoryEvents), len(actualHistoryEvents),
		"Length of expected(%d) and actual(%d) histories is not equal - actual history: \n%v",
		len(expectedHistoryEvents), len(actualHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) EqualHistoryEventsSuffix(expectedHistorySuffix string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistorySuffix)
	require.GreaterOrEqualf(h.t, len(actualHistoryEvents), len(expectedHistoryEvents),
		"Length of actual history(%d) must be greater or equal to the length of expected history suffix(%d) - actual history: \n%v",
		len(actualHistoryEvents), len(expectedHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents[len(actualHistoryEvents)-len(expectedHistoryEvents):])
}

func (h srvHistoryRequire) EqualHistoryEventsPrefix(expectedHistoryPrefix string, actualHistoryEvents []*historypb.HistoryEvent) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	expectedHistoryEvents, expectedEventsAttributes := h.parseHistory(expectedHistoryPrefix)
	require.GreaterOrEqualf(h.t, len(actualHistoryEvents), len(expectedHistoryEvents),
		"Length of actual history(%d) must be greater or equal to the length of expected history prefix(%d) - actual history: \n%v",
		len(actualHistoryEvents), len(expectedHistoryEvents), h.formatHistoryEvents(actualHistoryEvents, true))
	h.equalHistoryEvents(expectedHistoryEvents, expectedEventsAttributes, actualHistoryEvents[:len(expectedHistoryEvents)])
}

func (h srvHistoryRequire) equalHistoryEvents(
	expectedHistoryEvents []*historypb.HistoryEvent,
	expectedEventsAttributes []map[string]any,
	actualHistoryEvents []*historypb.HistoryEvent,
) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	actualHistoryEvents = h.sanitizeActualHistoryEventsForEquals(expectedHistoryEvents, actualHistoryEvents)
	expectedCompactHistory := h.formatHistoryEvents(expectedHistoryEvents, true)
	actualCompactHistory := h.formatHistoryEvents(actualHistoryEvents, true)
	require.Equal(h.t, expectedCompactHistory, actualCompactHistory)
	h.equalHistoryEventsAttributes(expectedEventsAttributes, actualHistoryEvents)
}

func (h srvHistoryRequire) sanitizeActualHistoryEventsForEquals(
	expectedHistoryEvents []*historypb.HistoryEvent,
	actualHistoryEvents []*historypb.HistoryEvent,
) []*historypb.HistoryEvent {
	if len(expectedHistoryEvents) != len(actualHistoryEvents) {
		panic("len(expectedHistoryEvents) != len(actualHistoryEvents)")
	}
	var sanitizedActualHistoryEvents []*historypb.HistoryEvent
	for i, actualHistoryEvent := range actualHistoryEvents {
		sanitizeEventID := expectedHistoryEvents[i].GetEventId() == 0
		sanitizeVersion := expectedHistoryEvents[i].GetVersion() == 0
		if !sanitizeEventID && !sanitizeVersion {
			sanitizedActualHistoryEvents = append(sanitizedActualHistoryEvents, actualHistoryEvent)
			continue
		}
		sanitizedActualHistoryEvent := proto.Clone(actualHistoryEvent).(*historypb.HistoryEvent)
		if sanitizeEventID {
			sanitizedActualHistoryEvent.EventId = 0
		}
		if sanitizeVersion {
			sanitizedActualHistoryEvent.Version = 0
		}
		sanitizedActualHistoryEvents = append(sanitizedActualHistoryEvents, sanitizedActualHistoryEvent)
	}
	return sanitizedActualHistoryEvents
}

func (h srvHistoryRequire) equalHistoryEventsAttributes(
	expectedEventsAttributes []map[string]any,
	actualHistoryEvents []*historypb.HistoryEvent,
) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	for i, expectedEventAttributes := range expectedEventsAttributes {
		if expectedEventAttributes == nil {
			continue
		}
		actualHistoryEvent := actualHistoryEvents[i]
		actualEventAttributes := reflect.ValueOf(actualHistoryEvent.Attributes).Elem().Field(0).Elem()
		h.equalExpectedMapToActualAttributes(expectedEventAttributes, actualEventAttributes, actualHistoryEvent.EventId, "")
	}
}

func (h srvHistoryRequire) formatHistoryEvents(historyEvents []*historypb.HistoryEvent, compact bool) string {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	if len(historyEvents) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, event := range historyEvents {
		var eventIDStr string
		if event.GetEventId() != 0 {
			eventIDStr = fmt.Sprintf("%3d ", event.GetEventId())
		}
		var versionStr string
		if event.GetVersion() != 0 {
			versionStr = fmt.Sprintf("%3s ", "v"+strconv.Itoa(int(event.GetVersion())))
		}
		var eventAttrsJSONStr string
		if !compact {
			eventAttrs := reflect.ValueOf(event.Attributes).Elem().Field(0).Elem().Interface()
			eventAttrsMap := h.structToMap(eventAttrs)
			eventAttrsJSONBytes, err := json.Marshal(eventAttrsMap)
			require.NoError(h.t, err)
			eventAttrsJSONStr = " " + string(eventAttrsJSONBytes)
		}
		_, _ = sb.WriteString(strings.Join([]string{eventIDStr, versionStr, event.GetEventType().String(), eventAttrsJSONStr, "\n"}, ""))
	}
	return sb.String()[:sb.Len()-1]
}

func (h srvHistoryRequire) structToMap(strct any) map[string]any {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	strctV := reflect.ValueOf(strct)
	strctT := strctV.Type()
	ret := map[string]any{}
	for i := 0; i < strctV.NumField(); i++ {
		field := strctV.Field(i)
		if !srvPublicRgx.MatchString(strctT.Field(i).Name) {
			continue
		}
		if field.Kind() == reflect.Pointer && field.IsNil() {
			continue
		}
		fieldName := strctT.Field(i).Name
		ret[fieldName] = h.fieldValue(field)
	}
	return ret
}

func (h srvHistoryRequire) fieldValue(field reflect.Value) any {
	if field.Kind() == reflect.Pointer && field.Elem().Kind() == reflect.Struct {
		return h.structToMap(field.Elem().Interface())
	} else if field.Kind() == reflect.Struct {
		return h.structToMap(field.Interface())
	} else if field.Kind() == reflect.Slice && field.Type() != srvTypeOfBytes {
		fvSlice := make([]any, field.Len())
		for i := 0; i < field.Len(); i++ {
			fvSlice[i] = h.fieldValue(field.Index(i))
		}
		return fvSlice
	} else if field.Kind() == reflect.Map {
		mr := field.MapRange()
		fvMap := make(map[string]any)
		for mr.Next() {
			key := mr.Key().Interface().(string)
			v := mr.Value()
			if v.Kind() == reflect.Pointer && v.IsNil() {
				continue
			}
			fvMap[key] = h.fieldValue(v)
		}
		return fvMap
	}
	fieldValue := field.Interface()
	if fieldValueBytes, ok := fieldValue.([]byte); ok {
		fieldValue = string(fieldValueBytes)
	}
	return fieldValue
}

func (h srvHistoryRequire) equalExpectedMapToActualAttributes(expectedMap map[string]any, actualAttributesV reflect.Value, eventID int64, attrPrefix string) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	if actualAttributesV.Kind() == reflect.Pointer {
		actualAttributesV = actualAttributesV.Elem()
	}
	for attrName, expectedValue := range expectedMap {
		var actualV reflect.Value
		if actualAttributesV.Kind() == reflect.Map {
			actualV = actualAttributesV.MapIndex(reflect.ValueOf(attrName))
		} else if actualAttributesV.Kind() == reflect.Struct {
			actualV = actualAttributesV.FieldByName(attrName)
		} else {
			if attrPrefix == "" {
				attrPrefix = "."
			}
			require.Failf(h.t, "", "Value of property %s for EventID=%v expected to be struct or map but was of type %s", attrPrefix, eventID, actualAttributesV.Type().String())
		}
		if actualV.Kind() == reflect.Invalid {
			require.Failf(h.t, "", "Expected property %s.%s wasn't found for EventID=%v", attrPrefix, attrName, eventID)
		}
		if expectedValue == nil {
			if !actualV.IsNil() {
				require.Failf(h.t, "", "Value of property %s.%s for EventID=%v expected to be nil", attrPrefix, attrName, eventID)
			}
			continue
		}
		if es, ok := expectedValue.([]any); ok {
			for i, ei := range es {
				eim := ei.(map[string]any)
				h.equalExpectedMapToActualAttributes(eim, actualV.Index(i), eventID, attrPrefix+"."+attrName+"["+strconv.Itoa(i)+"]")
			}
			continue
		}
		if em, ok := expectedValue.(map[string]any); ok {
			if actualV.IsNil() {
				require.Failf(h.t, "", "Value of property %s.%s for EventID=%v expected to be struct or map but was nil", attrPrefix, attrName, eventID)
			}
			h.equalExpectedMapToActualAttributes(em, actualV, eventID, attrPrefix+"."+attrName)
			continue
		}
		actualValue := actualV.Interface()
		if actualValueBytes, ok := actualValue.([]byte); ok {
			actualValue = string(actualValueBytes)
		}
		require.EqualValues(h.t, expectedValue, actualValue, "Values of %s.%s property are not equal for EventID=%v", attrPrefix, attrName, eventID)
	}
}

func (h srvHistoryRequire) parseHistory(history string) ([]*historypb.HistoryEvent, []map[string]any) {
	if th, ok := h.t.(interface{ Helper() }); ok {
		th.Helper()
	}
	var historyEvents []*historypb.HistoryEvent
	var eventsAttrs []map[string]any
	prevEventID := 0
	firstEvent := true
	for lineNum, eventLine := range strings.Split(history, "\n") {
		fields := strings.Fields(eventLine)
		if len(fields) == 0 || fields[0] == "//" {
			continue
		}
		nextFieldIndex := 0
		eventID, err := strconv.Atoi(fields[nextFieldIndex])
		if err == nil {
			nextFieldIndex++
		}
		if !firstEvent && eventID != 0 && eventID != prevEventID+1 {
			require.FailNowf(h.t, "", "Wrong EventID sequence after EventID %d on line %d", prevEventID, lineNum+1)
		}
		prevEventID = eventID
		firstEvent = false
		var eventVersion int
		if fields[nextFieldIndex][0:1] == "v" {
			eventVersion, err = strconv.Atoi(fields[nextFieldIndex][1:])
			if err != nil {
				require.FailNowf(h.t, "", "Wrong event version %s on line %d. Must be in v1 format", fields[nextFieldIndex], lineNum+1)
			}
			nextFieldIndex++
		}
		eventType, err := enumspb.EventTypeFromString(fields[nextFieldIndex])
		if err != nil {
			require.FailNowf(h.t, "", "Unknown event type %s for event on line %d", fields[nextFieldIndex], lineNum+1)
		}
		historyEvents = append(historyEvents, &historypb.HistoryEvent{
			EventId:   int64(eventID),
			Version:   int64(eventVersion),
			EventType: eventType,
		})
		nextFieldIndex++
		var jb strings.Builder
		for i := nextFieldIndex; i < len(fields); i++ {
			if strings.HasPrefix(fields[i], "//") {
				break
			}
			_, _ = jb.WriteString(fields[i])
			_, _ = jb.WriteRune(' ')
		}
		var eventAttrs map[string]any
		if jb.Len() > 0 {
			err = json.Unmarshal([]byte(jb.String()), &eventAttrs)
			if err != nil {
				require.FailNowf(h.t, err.Error(), "Failed to unmarshal attributes %q for event on line %d", jb.String(), lineNum+1)
			}
		}
		eventsAttrs = append(eventsAttrs, eventAttrs)
	}
	return historyEvents, eventsAttrs
}

// srvTimeValue is go.temporal.io/server/common/primitives/timestamp.TimeValue.
func srvTimeValue(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

// serialization shims the one use of
// go.temporal.io/server/common/persistence/serialization in the ported tests.
type srvSerializationShim struct{}

func (srvSerializationShim) NewSerializer() srvSerializer { return srvSerializer{} }

type srvSerializer struct{}

func (srvSerializer) DeserializeEvents(*commonpb.DataBlob) ([]*historypb.HistoryEvent, error) {
	return nil, nil
}

var serialization = srvSerializationShim{}
