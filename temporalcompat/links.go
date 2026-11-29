package temporalcompat

import (
	"encoding/json"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"google.golang.org/protobuf/proto"
)

// The server's frontend.maxlinksPerRequest and frontend.linkMaxSize.
const (
	maxLinksPerRequest = 10
	linkMaxSize        = 4000
)

// validateLinks is the server's WorkflowHandler.validateLinks, which checks
// the links a start, signal, signal-with-start, cancel request or terminate
// attaches to the event it writes.
func validateLinks(links []*commonpb.Link) error {
	if len(links) > maxLinksPerRequest {
		return serviceerror.NewInvalidArgumentf("cannot attach more than %d links per request, got %d", maxLinksPerRequest, len(links))
	}
	for _, l := range links {
		if size := proto.Size(l); size > linkMaxSize {
			return serviceerror.NewInvalidArgumentf("link exceeds allowed size of %d, got %d", linkMaxSize, size)
		}
		switch v := l.GetVariant().(type) {
		case *commonpb.Link_WorkflowEvent_:
			we := v.WorkflowEvent
			switch {
			case we.GetNamespace() == "":
				return serviceerror.NewInvalidArgument("workflow event link must not have an empty namespace field")
			case we.GetWorkflowId() == "":
				return serviceerror.NewInvalidArgument("workflow event link must not have an empty workflow ID field")
			case we.GetRunId() == "":
				return serviceerror.NewInvalidArgument("workflow event link must not have an empty run ID field")
			case we.GetEventRef().GetEventType() == enumspb.EVENT_TYPE_UNSPECIFIED && we.GetEventRef().GetEventId() != 0:
				return serviceerror.NewInvalidArgument("workflow event link ref cannot have an unspecified event type and a non-zero event ID")
			}
		case *commonpb.Link_BatchJob_:
			if v.BatchJob.GetJobId() == "" {
				return serviceerror.NewInvalidArgument("batch job link must not have an empty job ID")
			}
		default:
			return serviceerror.NewInvalidArgument("unsupported link variant")
		}
	}
	return nil
}

// linksJSON is links as a JSON array of protojson links, as the inbox
// messages, a run's start input and a terminate's record keep them.
func linksJSON(links []*commonpb.Link) json.RawMessage {
	if len(links) == 0 {
		return nil
	}
	parts := make([]json.RawMessage, len(links))
	for i, l := range links {
		parts[i] = pj(l)
	}
	b, err := json.Marshal(parts)
	if err != nil {
		panic(err)
	}
	return b
}

// decodeLinks reads what linksJSON wrote.
func decodeLinks(raw json.RawMessage) []*commonpb.Link {
	var parts []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &parts) != nil {
		return nil
	}
	links := make([]*commonpb.Link, 0, len(parts))
	for _, p := range parts {
		l := &commonpb.Link{}
		if decodeInto(p, l) == nil {
			links = append(links, l)
		}
	}
	return links
}
