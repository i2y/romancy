package temporalcompat

import (
	"slices"
	"sync/atomic"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/proto"
)

// A Temporal server gives each history event a TaskId from its shard's
// task ID sequence as it writes the event's batch
// (HistoryBuilder.assignTaskIDs): they increase over the events of a run
// and of the runs after it. Here one sequence serves the process:
// microseconds since the epoch, at least one more than the last ID. An
// event takes one when the server would write it: event 1 when its run is
// created (createRun); the events written before a workflow task starts as
// the task is laid out (layout), and its started event as a worker takes
// it (takeLocked); the rest of a round when it is recorded (record), and a
// terminate's when it is written (terminateIn). A later attempt's and a
// speculative task's scheduled and started events have none until they
// are recorded, as the server writes them then. The IDs are larger than a
// server's, so each event adds 5 or so bytes more to a history's size.
var lastTaskID atomic.Int64

// nextTaskID is the TaskId of the next history event written.
func nextTaskID() int64 {
	for {
		last := lastTaskID.Load()
		id := max(last+1, time.Now().UnixMicro())
		if lastTaskID.CompareAndSwap(last, id) {
			return id
		}
	}
}

// withTaskIDs is events with a TaskId on each: an event that has none
// takes one, in order, on a copy, since the readers of the task in flight
// may hold the events (inflightHistory, pendingTask).
func withTaskIDs(events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	out, copied := events, false
	for i, e := range events {
		if e.TaskId != 0 {
			continue
		}
		if !copied {
			out, copied = slices.Clone(events), true
		}
		c := proto.Clone(e).(*historypb.HistoryEvent)
		c.TaskId = nextTaskID()
		out[i] = c
	}
	return out
}
