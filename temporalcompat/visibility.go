package temporalcompat

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/i2y/romancy/temporalcompat/internal/visibility"
)

// Visibility: List, Count and Scan read the visibility records of every
// run of the namespace (runRecord) and filter and sort them in memory.
// There is no index: a call costs one pass over the namespace's runs.

// maxPageSize is a Temporal frontend's largest (and default) page size.
const maxPageSize = 1000

// DevServerSearchAttributes are the custom search attributes a Temporal
// dev server registers (temporal server start-dev).
var DevServerSearchAttributes = map[string]enumspb.IndexedValueType{
	"CustomKeywordField":  enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"CustomStringField":   enumspb.INDEXED_VALUE_TYPE_TEXT,
	"CustomTextField":     enumspb.INDEXED_VALUE_TYPE_TEXT,
	"CustomIntField":      enumspb.INDEXED_VALUE_TYPE_INT,
	"CustomDatetimeField": enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"CustomDoubleField":   enumspb.INDEXED_VALUE_TYPE_DOUBLE,
	"CustomBoolField":     enumspb.INDEXED_VALUE_TYPE_BOOL,
}

// visRun is a run as List and Count see it.
type visRun struct {
	rec  *runRecord
	sa   *commonpb.SearchAttributes
	memo *commonpb.Memo
	vals visibility.Record
}

// searchAttributeTypes are the system attributes and the registered
// custom ones.
func (f *Frontend) searchAttributeTypes(ctx context.Context) (map[string]visibility.Type, error) {
	types := maps.Clone(visibility.SystemAttributes)
	for k, t := range f.opts.SearchAttributes {
		if _, ok := types[k]; !ok {
			types[k] = t
		}
	}
	runtime, err := f.runtimeSearchAttributes(ctx)
	if err != nil {
		return nil, err
	}
	for k, t := range runtime {
		if _, ok := types[k]; !ok {
			types[k] = t
		}
	}
	return types, nil
}

// loadRuns reads the namespace's visibility records. The types are the
// system and registered attributes, and those the records' payloads name
// (their "type" metadata, or the JSON value's type).
func (f *Frontend) loadRuns(ctx context.Context) ([]*visRun, map[string]visibility.Type, error) {
	objs, err := f.app.Storage().FSListData(ctx, runPrefix(f.opts.Namespace))
	if err != nil {
		return nil, nil, err
	}
	types, err := f.searchAttributeTypes(ctx)
	if err != nil {
		return nil, nil, err
	}
	registered, err := f.customSearchAttributeTypes(ctx)
	if err != nil {
		return nil, nil, errSearchAttributeTypes(err)
	}
	runs := make([]*visRun, 0, len(objs))
	for _, o := range objs {
		rr := &runRecord{}
		if err := json.Unmarshal(o.Data, rr); err != nil {
			f.log.Warn("visibility: a run record does not decode", "path", o.Path, "error", err)
			continue
		}
		v := &visRun{rec: rr, sa: &commonpb.SearchAttributes{}, memo: &commonpb.Memo{}}
		if len(rr.SearchAttributes) > 0 {
			if err := decodeInto(rr.SearchAttributes, v.sa); err != nil {
				f.log.Warn("visibility: search attributes do not decode", "run", rr.RunID, "error", err)
			}
		}
		if len(rr.Memo) > 0 {
			if err := decodeInto(rr.Memo, v.memo); err != nil {
				f.log.Warn("visibility: memo does not decode", "run", rr.RunID, "error", err)
			}
		}
		listed := listedSearchAttributes(v.sa, registered)
		custom, used, err := visibility.DecodeSearchAttributes(v.sa, types)
		if err != nil {
			f.log.Warn("visibility: search attributes do not decode", "run", rr.RunID, "error", err)
			custom = visibility.Record{}
		}
		for k, t := range used {
			if _, ok := types[k]; !ok {
				types[k] = t
			}
		}
		v.sa = listed
		v.vals = custom
		maps.Copy(v.vals, rr.systemValues())
		runs = append(runs, v)
	}
	return runs, types, nil
}

// systemValues are a run's system search attributes.
func (rr *runRecord) systemValues() visibility.Record {
	vals := visibility.Record{
		"WorkflowId": rr.WorkflowID, "RunId": rr.RunID, "WorkflowType": rr.Type,
		"ExecutionStatus": rr.Status, "TaskQueue": rr.TaskQueue,
		"StartTime": rr.StartTime, "ExecutionTime": rr.ExecutionTime,
	}
	root := rr.root()
	vals["RootWorkflowId"], vals["RootRunId"] = root.GetWorkflowId(), root.GetRunId()
	if rr.ParentWorkflowID != "" {
		vals["ParentWorkflowId"], vals["ParentRunId"] = rr.ParentWorkflowID, rr.ParentRunID
	}
	if rr.HistoryLength > 0 {
		vals["HistoryLength"] = rr.HistoryLength
	}
	if rr.CloseTime != nil {
		vals["CloseTime"] = *rr.CloseTime
		vals["ExecutionDuration"] = int64(rr.CloseTime.Sub(rr.ExecutionTime))
	}
	return vals
}

// root is the run's root execution: a run that no parent started is its
// own root, as on a Temporal server.
func (rr *runRecord) root() *commonpb.WorkflowExecution {
	if rr.RootWorkflowID != "" {
		return &commonpb.WorkflowExecution{WorkflowId: rr.RootWorkflowID, RunId: rr.RootRunID}
	}
	return &commonpb.WorkflowExecution{WorkflowId: rr.WorkflowID, RunId: rr.RunID}
}

// info is the run as List returns it.
func (v *visRun) info() *workflowpb.WorkflowExecutionInfo {
	rr := v.rec
	info := &workflowpb.WorkflowExecutionInfo{
		Execution:        &commonpb.WorkflowExecution{WorkflowId: rr.WorkflowID, RunId: rr.RunID},
		Type:             &commonpb.WorkflowType{Name: rr.Type},
		StartTime:        timestamppb.New(rr.StartTime),
		ExecutionTime:    timestamppb.New(rr.ExecutionTime),
		Status:           statusEnums[rr.Status],
		HistoryLength:    rr.HistoryLength,
		TaskQueue:        rr.TaskQueue,
		FirstRunId:       rr.FirstRunID,
		SearchAttributes: v.sa,
		Memo:             v.memo,
		RootExecution:    rr.root(),
	}
	if rr.ParentWorkflowID != "" {
		info.ParentExecution = &commonpb.WorkflowExecution{WorkflowId: rr.ParentWorkflowID, RunId: rr.ParentRunID}
	}
	if rr.CloseTime != nil {
		info.CloseTime = timestamppb.New(*rr.CloseTime)
		info.ExecutionDuration = durationpb.New(rr.CloseTime.Sub(rr.ExecutionTime))
	}
	return info
}

func parseQuery(query string, types map[string]visibility.Type) (*visibility.Query, error) {
	q, err := visibility.Parse(query, types)
	if err != nil {
		return nil, serviceerror.NewInvalidArgument(err.Error())
	}
	return q, nil
}

// filterRuns are the runs that match query, in its order.
func (f *Frontend) filterRuns(ctx context.Context, query string) ([]*visRun, *visibility.Query, error) {
	runs, types, err := f.loadRuns(ctx)
	if err != nil {
		return nil, nil, err
	}
	q, err := parseQuery(query, types)
	if err != nil {
		return nil, nil, err
	}
	runs = slices.DeleteFunc(runs, func(v *visRun) bool { return !q.Match(v.vals) })
	slices.SortStableFunc(runs, func(a, b *visRun) int { return q.Compare(a.vals, b.vals) })
	return runs, q, nil
}

// page is the page of runs after the token's run, and the token of the
// next page. As in a Temporal server's SQL visibility, a full page has a
// token, so the page after a full last one is empty and has none. A token
// holds the last run's values, so a run that starts or closes between two
// pages does not shift the pages after it.
func page(runs []*visRun, q *visibility.Query, size int, token []byte) ([]*visRun, []byte, error) {
	if len(token) > 0 {
		after, err := decodeCursor(token)
		if err != nil {
			return nil, nil, serviceerror.NewInvalidArgument("invalid next page token")
		}
		runs = runs[sort.Search(len(runs), func(i int) bool { return q.Compare(after, runs[i].vals) < 0 }):]
	}
	if size <= 0 || size > maxPageSize {
		size = maxPageSize
	}
	if len(runs) < size {
		return runs, nil, nil
	}
	runs = runs[:size]
	next, err := encodeCursor(runs[size-1].vals)
	return runs, next, err
}

// listedSearchAttributes are search attributes as a Temporal server's SQL
// visibility lists them (processRowSearchAttributes): each payload of a
// registered custom or predefined attribute has the attribute's type as its
// "type" metadata, whatever type it was written with. The others are as
// written. The result is a copy when a payload changes.
func listedSearchAttributes(sa *commonpb.SearchAttributes, custom map[string]enumspb.IndexedValueType) *commonpb.SearchAttributes {
	var out *commonpb.SearchAttributes
	for name, p := range sa.GetIndexedFields() {
		typ, err := searchAttributeType(custom, name, customSearchAttributeCategory|predefinedSearchAttributeCategory)
		if err != nil || typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED || p == nil ||
			string(p.GetMetadata()[searchAttributeMetadataType]) == typ.String() {
			continue
		}
		if out == nil {
			out = proto.Clone(sa).(*commonpb.SearchAttributes)
		}
		q := out.GetIndexedFields()[name]
		if q.Metadata == nil {
			q.Metadata = map[string][]byte{}
		}
		q.Metadata[searchAttributeMetadataType] = []byte(typ.String())
	}
	if out == nil {
		return sa
	}
	return out
}

func infos(runs []*visRun) []*workflowpb.WorkflowExecutionInfo {
	out := make([]*workflowpb.WorkflowExecutionInfo, 0, len(runs))
	for _, v := range runs {
		out = append(out, v.info())
	}
	return out
}

func (s *service) ListWorkflowExecutions(ctx context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	runs, q, err := s.f.filterRuns(ctx, req.GetQuery())
	if err != nil {
		return nil, err
	}
	runs, next, err := page(runs, q, int(req.GetPageSize()), req.GetNextPageToken())
	if err != nil {
		return nil, err
	}
	return &workflowservice.ListWorkflowExecutionsResponse{Executions: infos(runs), NextPageToken: next}, nil
}

// ScanWorkflowExecutions is deprecated in favor of List; the SDK still has it.
//
//nolint:staticcheck // the RPC's own messages are deprecated
func (s *service) ScanWorkflowExecutions(ctx context.Context, req *workflowservice.ScanWorkflowExecutionsRequest) (*workflowservice.ScanWorkflowExecutionsResponse, error) {
	res, err := s.ListWorkflowExecutions(ctx, &workflowservice.ListWorkflowExecutionsRequest{
		Namespace: req.GetNamespace(), PageSize: req.GetPageSize(), NextPageToken: req.GetNextPageToken(), Query: req.GetQuery(),
	})
	if err != nil {
		return nil, err
	}
	return &workflowservice.ScanWorkflowExecutionsResponse{Executions: res.GetExecutions(), NextPageToken: res.GetNextPageToken()}, nil
}

var groupByClause = regexp.MustCompile(`(?is)(?:^|\s)group\s+by\s+([A-Za-z_][A-Za-z0-9_]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_]*)*)\s*$`)

func (s *service) CountWorkflowExecutions(ctx context.Context, req *workflowservice.CountWorkflowExecutionsRequest) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	if err := s.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	query, groupBy := req.GetQuery(), ""
	if m := groupByClause.FindStringSubmatchIndex(query); m != nil {
		fields := strings.Split(query[m[2]:m[3]], ",")
		groupBy, query = strings.TrimSpace(fields[0]), query[:m[0]]
		switch {
		case len(fields) > 1:
			return nil, serviceerror.NewInvalidArgument("invalid query: operation is not supported: 'group by' clause supports only a single field")
		case groupBy != "ExecutionStatus":
			return nil, serviceerror.NewInvalidArgument("invalid query: operation is not supported: 'group by' clause is only supported for ExecutionStatus search attribute")
		}
	}
	runs, _, err := s.f.filterRuns(ctx, query)
	if err != nil {
		return nil, err
	}
	res := &workflowservice.CountWorkflowExecutionsResponse{Count: int64(len(runs))}
	if groupBy == "" {
		return res, nil
	}
	counts := map[string]int64{}
	for _, v := range runs {
		counts[v.rec.Status]++
	}
	for _, st := range slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	}) {
		res.Groups = append(res.Groups, &workflowservice.CountWorkflowExecutionsResponse_AggregationGroup{
			GroupValues: []*commonpb.Payload{keywordPayload(st)}, Count: counts[st],
		})
	}
	return res, nil
}

func keywordPayload(s string) *commonpb.Payload {
	data, _ := json.Marshal(s)
	return &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain"), "type": []byte("Keyword")},
		Data:     data,
	}
}

// The deprecated list calls, with their structured filters.

func (s *service) ListOpenWorkflowExecutions(ctx context.Context, req *workflowservice.ListOpenWorkflowExecutionsRequest) (*workflowservice.ListOpenWorkflowExecutionsResponse, error) {
	runs, next, err := s.listFiltered(ctx, req.GetNamespace(), req.GetMaximumPageSize(), req.GetNextPageToken(), false,
		req.GetStartTimeFilter(), req.GetExecutionFilter(), req.GetTypeFilter(), nil)
	if err != nil {
		return nil, err
	}
	return &workflowservice.ListOpenWorkflowExecutionsResponse{Executions: infos(runs), NextPageToken: next}, nil
}

func (s *service) ListClosedWorkflowExecutions(ctx context.Context, req *workflowservice.ListClosedWorkflowExecutionsRequest) (*workflowservice.ListClosedWorkflowExecutionsResponse, error) {
	runs, next, err := s.listFiltered(ctx, req.GetNamespace(), req.GetMaximumPageSize(), req.GetNextPageToken(), true,
		req.GetStartTimeFilter(), req.GetExecutionFilter(), req.GetTypeFilter(), req.GetStatusFilter())
	if err != nil {
		return nil, err
	}
	return &workflowservice.ListClosedWorkflowExecutionsResponse{Executions: infos(runs), NextPageToken: next}, nil
}

// listFiltered lists open runs by start time or closed runs by close time
// (the time filter applies to that time), newest first.
func (s *service) listFiltered(ctx context.Context, ns string, size int32, token []byte, closed bool,
	tf interface {
		GetEarliestTime() *timestamppb.Timestamp
		GetLatestTime() *timestamppb.Timestamp
	},
	ef interface {
		GetWorkflowId() string
		GetRunId() string
	},
	typ interface{ GetName() string },
	sf interface {
		GetStatus() enumspb.WorkflowExecutionStatus
	},
) ([]*visRun, []byte, error) {
	if err := s.f.checkNamespace(ns); err != nil {
		return nil, nil, err
	}
	clause := "ExecutionStatus = 'Running'"
	timeAttr := "StartTime"
	if closed {
		clause, timeAttr = "ExecutionStatus != 'Running'", "CloseTime"
	}
	if t := tf.GetEarliestTime(); t != nil && t.AsTime().After(time.Unix(0, 0)) {
		clause += fmt.Sprintf(" AND %s >= '%s'", timeAttr, t.AsTime().UTC().Format(time.RFC3339Nano))
	}
	if t := tf.GetLatestTime(); t != nil && t.AsTime().After(time.Unix(0, 0)) {
		clause += fmt.Sprintf(" AND %s <= '%s'", timeAttr, t.AsTime().UTC().Format(time.RFC3339Nano))
	}
	if id := ef.GetWorkflowId(); id != "" {
		clause += " AND WorkflowId = " + quote(id)
	}
	if id := ef.GetRunId(); id != "" {
		clause += " AND RunId = " + quote(id)
	}
	if name := typ.GetName(); name != "" {
		clause += " AND WorkflowType = " + quote(name)
	}
	if sf != nil {
		if st := sf.GetStatus(); st != enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED {
			for name, e := range statusEnums {
				if e == st {
					clause += " AND ExecutionStatus = " + quote(name)
				}
			}
		}
	}
	runs, q, err := s.f.filterRuns(ctx, clause+" ORDER BY "+timeAttr+" DESC")
	if err != nil {
		return nil, nil, err
	}
	return page(runs, q, int(size), token)
}

// quote is a query string literal.
func quote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", "''") + "'"
}

func (s *service) GetSearchAttributes(ctx context.Context, _ *workflowservice.GetSearchAttributesRequest) (*workflowservice.GetSearchAttributesResponse, error) {
	keys, err := s.f.searchAttributeTypes(ctx)
	if err != nil {
		return nil, err
	}
	return &workflowservice.GetSearchAttributesResponse{Keys: keys}, nil
}

// A page token is the last run's values, each with its type.

type cursorValue struct {
	T string          `json:"t"`
	V json.RawMessage `json:"v"`
}

func encodeCursor(rec visibility.Record) ([]byte, error) {
	out := make(map[string]cursorValue, len(rec))
	for k, v := range rec {
		var t string
		switch v.(type) {
		case string:
			t = "s"
		case int64:
			t = "i"
		case float64:
			t = "f"
		case bool:
			t = "b"
		case time.Time:
			t = "t"
		case []string:
			t = "l"
		default:
			continue
		}
		data, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		out[k] = cursorValue{T: t, V: data}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return []byte(base64.RawURLEncoding.EncodeToString(data)), nil
}

func decodeCursor(token []byte) (visibility.Record, error) {
	data, err := base64.RawURLEncoding.DecodeString(string(token))
	if err != nil {
		return nil, err
	}
	var in map[string]cursorValue
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	rec := visibility.Record{}
	for k, cv := range in {
		var err error
		switch cv.T {
		case "s":
			var v string
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		case "i":
			var v int64
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		case "f":
			var v float64
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		case "b":
			var v bool
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		case "t":
			var v time.Time
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		case "l":
			var v []string
			err = json.Unmarshal(cv.V, &v)
			rec[k] = v
		default:
			err = fmt.Errorf("unknown value type %q", cv.T)
		}
		if err != nil {
			return nil, err
		}
	}
	if _, ok := rec["RunId"].(string); !ok {
		return nil, fmt.Errorf("no run ID")
	}
	return rec, nil
}
