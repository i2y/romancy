package replay

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/i2y/romancy/internal/storage"
)

// PatchMarkerActivityPrefix is the activity ID prefix of a patch marker.
const PatchMarkerActivityPrefix = "romancy.patch:"

// PatchHistory is the part of a run's initial history that patch decisions
// use. The recorded sequences are immutable once the run starts; the run's
// progress through them lives on ExecutionContext.
type PatchHistory struct {
	recordedSeqs   map[string]int64
	maxRecordedSeq int64
	markers        map[string]struct{}
}

// NewPatchHistory returns an empty PatchHistory.
func NewPatchHistory() *PatchHistory {
	return &PatchHistory{
		recordedSeqs: make(map[string]int64),
		markers:      make(map[string]struct{}),
	}
}

// NoteRecorded records the history row ID of an entry that went into the
// replay cache. Events are read in row order, so a repeated activity ID keeps
// the row of the entry the cache keeps: the last one.
func (h *PatchHistory) NoteRecorded(activityID string, rowID int64) {
	h.recordedSeqs[activityID] = rowID
	if rowID > h.maxRecordedSeq {
		h.maxRecordedSeq = rowID
	}
}

// NoteMarker records the patch ID of a marker event. A malformed marker is
// ignored: it cannot answer for any patch ID.
func (h *PatchHistory) NoteMarker(event *storage.HistoryEvent) {
	var data struct {
		PatchID string `json:"patch_id"`
	}
	if err := json.Unmarshal(event.EventData, &data); err != nil || data.PatchID == "" {
		return
	}
	h.markers[data.PatchID] = struct{}{}
}

// RecordedSeq returns the history row ID of a recorded entry.
func (h *PatchHistory) RecordedSeq(activityID string) (int64, bool) {
	rowID, ok := h.recordedSeqs[activityID]
	return rowID, ok
}

// MaxRecordedSeq returns the largest history row ID among recorded entries.
func (h *PatchHistory) MaxRecordedSeq() int64 {
	return h.maxRecordedSeq
}

// HasMarker reports whether the history contains a marker for patchID.
func (h *PatchHistory) HasMarker(patchID string) bool {
	_, ok := h.markers[patchID]
	return ok
}

// DecidePatchAnswer is the pure patch decision: an existing marker means the
// instance already took the new code; otherwise recorded history beyond the
// point replay has reached was written by code that went past this call
// without it, so the instance keeps the old code. writeMarker is true only
// when this run is the first to reach the call and must leave the marker.
func DecidePatchAnswer(hasMarker bool, maxRecordedSeq, replayedSeq int64) (answer, writeMarker bool) {
	if hasMarker {
		return true, false
	}
	if maxRecordedSeq > replayedSeq {
		return false, false
	}
	return true, true
}

// PatchDecider is one run's patch decision state: the immutable history the
// run started with, how far replay has read through it, and the answers
// already given. Its mutex guards the mutable state because activities may
// hit the replay cache from several goroutines.
type PatchDecider struct {
	mu          sync.Mutex
	history     *PatchHistory
	replayedSeq int64
	memo        map[string]bool
}

// NewPatchDecider returns the patch decision state of a run. A nil history
// is treated as empty.
func NewPatchDecider(history *PatchHistory) *PatchDecider {
	if history == nil {
		history = NewPatchHistory()
	}
	return &PatchDecider{
		history: history,
		memo:    make(map[string]bool),
	}
}

// NoteCacheHit advances the run's replay position when activityID is one of
// the entries loaded from history at run start. Entries recorded during this
// run are not in the history, so reading them back does not count as replay.
func (d *PatchDecider) NoteCacheHit(activityID string) {
	rowID, ok := d.history.RecordedSeq(activityID)
	if !ok {
		return
	}
	d.mu.Lock()
	if rowID > d.replayedSeq {
		d.replayedSeq = rowID
	}
	d.mu.Unlock()
}

// Memoized returns the answer this run has already given for patchID.
func (d *PatchDecider) Memoized(patchID string) (answer, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	answer, ok = d.memo[patchID]
	return answer, ok
}

// Decide answers for patchID in this run and memoizes the answer. The second
// return value is true when the caller must append the patch marker; the memo
// is written before the append so the answer of this run cannot change
// whether or not the append succeeds.
func (d *PatchDecider) Decide(patchID string) (answer, writeMarker bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if memo, ok := d.memo[patchID]; ok {
		return memo, false
	}
	answer, writeMarker = DecidePatchAnswer(
		d.history.HasMarker(patchID), d.history.MaxRecordedSeq(), d.replayedSeq)
	d.memo[patchID] = answer
	return answer, writeMarker
}

// DecidePatch answers for patchID in this run and memoizes the answer. The
// second return value is true when the caller must append the patch marker.
func (ec *ExecutionContext) DecidePatch(patchID string) (answer, writeMarker bool) {
	if ec.patches == nil {
		ec.patches = NewPatchDecider(nil)
	}
	return ec.patches.Decide(patchID)
}

// MemoizedPatch returns the answer this run has already given for patchID.
func (ec *ExecutionContext) MemoizedPatch(patchID string) (answer, ok bool) {
	if ec.patches == nil {
		return false, false
	}
	return ec.patches.Memoized(patchID)
}

// RecordPatchMarker appends the marker of patchID with the run's fenced
// history append. The marker itself is not a replay-cache entry.
func (ec *ExecutionContext) RecordPatchMarker(patchID string) error {
	data, err := json.Marshal(struct {
		PatchID string `json:"patch_id"`
	}{PatchID: patchID})
	if err != nil {
		return fmt.Errorf("failed to serialize patch marker: %w", err)
	}
	return ec.engine.storage.AppendHistoryIfLocked(ec.ctx, &storage.HistoryEvent{
		InstanceID: ec.instanceID,
		ActivityID: PatchMarkerActivityPrefix + patchID,
		EventType:  storage.HistoryPatchMarker,
		EventData:  data,
		DataType:   "json",
	}, ec.lockID)
}

// noteRecordedCacheHit advances the run's replay position when activityID is
// one of the entries loaded from history at run start.
func (ec *ExecutionContext) noteRecordedCacheHit(activityID string) {
	if ec.patches != nil {
		ec.patches.NoteCacheHit(activityID)
	}
}
