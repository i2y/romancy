package temporalcompat

import (
	"context"
	"slices"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/protobuf/proto"
)

// A Temporal server hands search attributes out typed: a payload of a
// registered or predefined attribute without "type" metadata gets the name
// of the attribute's type (ApplyTypeMap), in the history events that carry
// them (ProcessOutgoingSearchAttributes: history reads and workflow tasks)
// and in DescribeWorkflowExecution. The types are those registered when
// the attributes are read; the history keeps what was written, and its
// size does not count the metadata.

// eventSearchAttributes is the search attributes of an event of a type
// that carries them.
func eventSearchAttributes(e *historypb.HistoryEvent) *commonpb.SearchAttributes {
	switch e.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED:
		return e.GetWorkflowExecutionStartedEventAttributes().GetSearchAttributes()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW:
		return e.GetWorkflowExecutionContinuedAsNewEventAttributes().GetSearchAttributes()
	case enumspb.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED:
		return e.GetStartChildWorkflowExecutionInitiatedEventAttributes().GetSearchAttributes()
	case enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES:
		return e.GetUpsertWorkflowSearchAttributesEventAttributes().GetSearchAttributes()
	}
	return nil
}

// untypedSearchAttributes reports whether a payload of sa has no type.
func untypedSearchAttributes(sa *commonpb.SearchAttributes) bool {
	for _, p := range sa.GetIndexedFields() {
		if _, ok := p.GetMetadata()[searchAttributeMetadataType]; !ok {
			return true
		}
	}
	return false
}

// applySearchAttributeTypes is the server's ApplyTypeMap, with the
// namespace's custom attributes and the predefined ones.
func applySearchAttributeTypes(sa *commonpb.SearchAttributes, custom map[string]enumspb.IndexedValueType) {
	for name, p := range sa.GetIndexedFields() {
		if _, ok := p.GetMetadata()[searchAttributeMetadataType]; ok {
			continue
		}
		typ, err := searchAttributeType(custom, name, customSearchAttributeCategory|predefinedSearchAttributeCategory)
		if err != nil || typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
			continue
		}
		if p.Metadata == nil {
			p.Metadata = map[string][]byte{}
		}
		p.Metadata[searchAttributeMetadataType] = []byte(typ.String())
	}
}

// errSearchAttributeTypes is the server's answer when it cannot read the
// types (ErrUnableToGetSearchAttributesMessage).
func errSearchAttributeTypes(err error) error {
	return serviceerror.NewUnavailablef("Unable to get search attributes: %v.", err)
}

// typedEvents is events with their search attributes typed. An event that
// has untyped ones is a copy, since the events may be the run driver's;
// changed reports whether there was one.
func (f *Frontend) typedEvents(ctx context.Context, events []*historypb.HistoryEvent) (out []*historypb.HistoryEvent, changed bool, err error) {
	var custom map[string]enumspb.IndexedValueType
	out = events
	for i, e := range events {
		if !untypedSearchAttributes(eventSearchAttributes(e)) {
			continue
		}
		if !changed {
			if custom, err = f.customSearchAttributeTypes(ctx); err != nil {
				return nil, false, errSearchAttributeTypes(err)
			}
			out, changed = slices.Clone(events), true
		}
		c := proto.Clone(e).(*historypb.HistoryEvent)
		applySearchAttributeTypes(eventSearchAttributes(c), custom)
		out[i] = c
	}
	return out, changed, nil
}

// typedTask is a workflow task as its worker gets it, its history typed
// (typedEvents): a copy when the history changes. A task whose types
// cannot be read goes out as it is: the worker has it already.
func (f *Frontend) typedTask(ctx context.Context, resp *workflowservice.PollWorkflowTaskQueueResponse) *workflowservice.PollWorkflowTaskQueueResponse {
	events, changed, err := f.typedEvents(ctx, resp.GetHistory().GetEvents())
	if err != nil {
		f.log.Warn("workflow task: its search attributes go out untyped", "error", err)
		return resp
	}
	if !changed {
		return resp
	}
	c := proto.Clone(resp).(*workflowservice.PollWorkflowTaskQueueResponse)
	c.History.Events = events
	return c
}

// typedSearchAttributes is sa typed: a copy when it has untyped payloads.
func (f *Frontend) typedSearchAttributes(ctx context.Context, sa *commonpb.SearchAttributes) (*commonpb.SearchAttributes, error) {
	if !untypedSearchAttributes(sa) {
		return sa, nil
	}
	custom, err := f.customSearchAttributeTypes(ctx)
	if err != nil {
		return nil, errSearchAttributeTypes(err)
	}
	c := proto.Clone(sa).(*commonpb.SearchAttributes)
	applySearchAttributeTypes(c, custom)
	return c, nil
}
