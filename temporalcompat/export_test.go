package temporalcompat

// SetBeforeCloseRound makes the frontend call fn just before it records a
// round that closes a run: after its own check of the inbox, before the
// check under the workflow ID's lock.
func SetBeforeCloseRound(f *Frontend, fn func(wfID string)) { f.beforeCloseRound = fn }
