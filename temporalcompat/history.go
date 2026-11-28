package temporalcompat

import (
	"context"
	"encoding/json"

	historypb "go.temporal.io/api/history/v1"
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
