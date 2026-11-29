package temporalcompat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// historyToken is a page token of GetWorkflowExecutionHistory, as a
// Temporal server's HistoryContinuation: the run, the events between First
// and Next (exclusive) of the history the first page saw, whether more of
// them follow (Paging), and whether the run was open. A long poll with a
// token that is not Paging waits for an event at Next or after.
type historyToken struct {
	RunID   string `json:"run"`
	First   int64  `json:"first,omitempty"`
	Next    int64  `json:"next,omitempty"`
	Running bool   `json:"running,omitempty"`
	Paging  bool   `json:"paging,omitempty"`
	// Suffix is a workflow task's events that the history does not have,
	// a transient attempt's or a speculative task's scheduled and started
	// events (the server's TransientWorkflowTask), as a marshaled History:
	// the last page ends with them.
	Suffix []byte `json:"suffix,omitempty"`
}

// suffix is the events the last page ends with.
func (t *historyToken) suffix() ([]*historypb.HistoryEvent, error) {
	if len(t.Suffix) == 0 {
		return nil, nil
	}
	h := &historypb.History{}
	if err := proto.Unmarshal(t.Suffix, h); err != nil {
		return nil, err
	}
	return h.GetEvents(), nil
}

// taskHistory is the history a workflow task carries to its worker, as a
// Temporal server pages it (setHistoryForRecordWfTaskStartedResp, and
// getHistoryForQueryTask for a query task): the first page of events and
// a token of GetWorkflowExecutionHistory for the rest. events' last
// unwritten events are not in the history (a transient attempt's or a
// speculative task's scheduled and started events): they end the last
// page, outside the count. running is the token's: the run's for a query
// task, false for a workflow task, as on the server.
func taskHistory(runID string, events []*historypb.HistoryEvent, unwritten int, running bool) (page *historypb.History, token []byte) {
	written, size := events[:max(len(events)-unwritten, 0)], historyPageSize(0)
	if len(written) <= size {
		return &historypb.History{Events: events}, nil
	}
	tok := &historyToken{RunID: runID, First: written[size].GetEventId(), Next: nextEventID(written), Running: running, Paging: true}
	if len(written) < len(events) {
		tok.Suffix, _ = proto.Marshal(&historypb.History{Events: events[len(written):]})
	}
	return &historypb.History{Events: written[:size:size]}, tok.encode()
}

func (t *historyToken) encode() []byte {
	b, _ := json.Marshal(t)
	return b
}

// decodeHistoryToken reads a token of GetWorkflowExecutionHistory; "wait"
// is what earlier versions gave a long poll of the close event.
func decodeHistoryToken(b []byte) (*historyToken, error) {
	if string(b) == "wait" {
		return &historyToken{Running: true}, nil
	}
	var t historyToken
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// historyNow is the history of a run a read shows now, and whether the run
// is open. The history of an open run has the events of the workflow task
// in flight (inflightHistory), which the worker of this process asks for
// while it handles the task (a sticky cache miss), until the round that
// records them is longer: a read never shows less than one before it.
func (f *Frontend) historyNow(ctx context.Context, wfID, runID string) ([]*historypb.HistoryEvent, bool, error) {
	v, err := f.view(ctx, wfID, runID)
	if err != nil {
		return nil, false, err
	}
	if v.closed != nil {
		return v.events, false, nil
	}
	if full := f.inflightHistory(runID); len(full) > len(v.events) {
		return full, true, nil
	}
	return v.events, true, nil
}

// nextEventID is the ID the next event of a history gets.
func nextEventID(events []*historypb.HistoryEvent) int64 {
	if len(events) == 0 {
		return 1
	}
	return events[len(events)-1].GetEventId() + 1
}

// historyPage is the events from first to next (exclusive), at most size
// of them, and whether more follow. A Temporal server's page holds whole
// event batches, at least size events but for the last page; here it
// holds size events.
func historyPage(events []*historypb.HistoryEvent, first, next int64, size int) ([]*historypb.HistoryEvent, bool) {
	page := []*historypb.HistoryEvent{}
	for _, e := range events {
		if id := e.GetEventId(); id >= first && id < next {
			if len(page) == size {
				return page, true
			}
			page = append(page, e)
		}
	}
	return page, false
}

// historyPageSize is a Temporal server's page size of
// GetWorkflowExecutionHistory: 256 events at most, and by default.
func historyPageSize(n int32) int {
	if n <= 0 || n > 256 {
		return 256
	}
	return int(n)
}

// followsNextRunID reports whether the client says it follows the run after
// a completed, failed or timed-out one: the "supported-features" header
// names follows-next-run-id, as a Temporal server's version checker reads
// it (ClientSupportsFeature). The Go SDK sends no such header.
func followsNextRunID(ctx context.Context) bool {
	v := metadata.ValueFromIncomingContext(ctx, "supported-features")
	return len(v) > 0 && slices.Contains(strings.Split(v[0], ","), "follows-next-run-id")
}

// followEvent is a close event as a read of the close event only gives it
// to a client that does not follow the next run (FixFollowEvents): a close
// that names the next run is a continued-as-new event naming it, with the
// close's result or failure.
func followEvent(e *historypb.HistoryEvent) *historypb.HistoryEvent {
	a := &historypb.WorkflowExecutionContinuedAsNewEventAttributes{}
	switch e.GetEventType() {
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
		at := e.GetWorkflowExecutionCompletedEventAttributes()
		a.NewExecutionRunId, a.LastCompletionResult = at.GetNewExecutionRunId(), at.GetResult()
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
		at := e.GetWorkflowExecutionFailedEventAttributes()
		a.NewExecutionRunId, a.Failure = at.GetNewExecutionRunId(), at.GetFailure() //nolint:staticcheck // the server's fake event carries it
	case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
		a.NewExecutionRunId = e.GetWorkflowExecutionTimedOutEventAttributes().GetNewExecutionRunId()
		a.Failure = &failurepb.Failure{ //nolint:staticcheck // as above
			Message: "workflow timeout", Source: "Server",
			FailureInfo: &failurepb.Failure_TimeoutFailureInfo{TimeoutFailureInfo: &failurepb.TimeoutFailureInfo{
				TimeoutType: enumspb.TIMEOUT_TYPE_START_TO_CLOSE,
			}},
		}
	}
	if a.NewExecutionRunId == "" {
		return e
	}
	return &historypb.HistoryEvent{
		EventId: e.GetEventId(), EventTime: e.GetEventTime(), EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW,
		Version: e.GetVersion(), TaskId: e.GetTaskId(),
		Attributes: &historypb.HistoryEvent_WorkflowExecutionContinuedAsNewEventAttributes{WorkflowExecutionContinuedAsNewEventAttributes: a},
	}
}
