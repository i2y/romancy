package temporalcompat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"go.temporal.io/api/serviceerror"

	"github.com/i2y/romancy/internal/storage"
)

// signalRequestPath is the record of a signal request a run took, by the
// request's ID: a Temporal server's SignalRequestedIds, which make a request
// whose ID the run already took a no-op. As there, a run keeps its records
// after it closes.
func signalRequestPath(ns, runID, requestID string) string {
	h := sha256.Sum256([]byte(requestID))
	return "/temporal/" + nsKey(ns) + "/sigreq/" + runID + "/" + hex.EncodeToString(h[:])
}

// signalRequested reports whether the run took a signal request with this
// ID (never for a request without one).
func signalRequested(tx context.Context, st storage.Storage, ns, runID, requestID string) (bool, error) {
	if requestID == "" {
		return false, nil
	}
	obj, err := st.FSGet(tx, signalRequestPath(ns, runID, requestID))
	return obj != nil, err
}

// addSignalRequested records that the run took the signal request.
func addSignalRequested(tx context.Context, st storage.Storage, ns, runID, requestID string) error {
	if requestID == "" {
		return nil
	}
	return st.FSPut(tx, signalRequestPath(ns, runID, requestID), []byte("{}"), fsOwner, 0)
}

// errSignalsLimitExceeded is a Temporal server's ErrSignalsLimitExceeded.
func errSignalsLimitExceeded() error {
	return serviceerror.NewInvalidArgument("exceeded workflow execution limit for signal events")
}

// signalsLimitReached is the signal-count part of the server's
// ValidateSignal (the size part is checked where a request comes in): a run
// that took MaximumSignalsPerExecution signals takes no more.
func (f *Frontend) signalsLimitReached(rec *wfRecord) bool {
	limit := f.opts.MaximumSignalsPerExecution
	if limit > 0 && rec.Signals >= int64(limit) {
		f.log.Info("Execution limit reached for maximum signals", "wf", rec.WorkflowID, "run", rec.RunID, "signal_count", rec.Signals)
		return true
	}
	return false
}

// takeSignal puts a signal into the inbox of the open run whose record tx
// holds (at version), counts it, and records its request ID.
func (f *Frontend) takeSignal(tx context.Context, rec *wfRecord, version int64, m InboxMessage, requestID string) (*sentMessage, error) {
	st := f.app.Storage()
	if err := addSignalRequested(tx, st, f.opts.Namespace, rec.RunID, requestID); err != nil {
		return nil, err
	}
	id, data, err := publishInbox(tx, st, rec.RunID, m)
	if err != nil {
		return nil, err
	}
	rec.Signals++
	if err := writeRecord(tx, st, wfPath(f.opts.Namespace, rec.WorkflowID), rec, version); err != nil {
		return nil, err
	}
	return &sentMessage{runID: rec.RunID, id: id, data: data}, nil
}
