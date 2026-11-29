package romancy

import "fmt"

// HistoryStats describes the history an instance has recorded in its current iteration (since it
// started or last called Recur). The history of an iteration that follows a Recur starts with the
// record of that Recur, which holds the iteration's input.
type HistoryStats struct {
	Events int   // number of history events
	Bytes  int64 // total size of the events' stored data, in bytes
}

// GetHistoryStats returns the stats of the history recorded before this call. From workflow code
// it is a recorded step: the first run reads the history, and a replay returns the value that run
// read, so the workflow may branch on it, for example to Recur before its history grows large.
// Inside an activity body it reads the current history and records nothing.
func GetHistoryStats(ctx *WorkflowContext) (HistoryStats, error) {
	return runStep(ctx, "romancy.history_stats", func(c *WorkflowContext) (HistoryStats, error) {
		s := c.Storage()
		if s == nil {
			return HistoryStats{}, fmt.Errorf("history stats need workflow storage")
		}
		events, byteCount, err := s.GetHistoryStats(c.Context(), c.InstanceID())
		if err != nil {
			return HistoryStats{}, err
		}
		return HistoryStats{Events: events, Bytes: byteCount}, nil
	})
}
