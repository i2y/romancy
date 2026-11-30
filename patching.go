package romancy

import (
	"fmt"
	"log/slog"
)

// maxPatchIDBytes bounds patch IDs, as schedule IDs are bounded.
const maxPatchIDBytes = 200

// Patched reports whether this instance runs the code introduced with the
// patch id. Use it when workflow code changes while instances of the
// workflow are still running:
//
//	if romancy.Patched(ctx, "send-receipt") {
//	    // new code
//	} else {
//	    // the code running instances started with
//	}
//
// The first time an instance reaches the call it takes the new code and
// records a marker, unless an earlier run of the instance had already gone
// past this point; in that case it keeps the old code. Later runs answer the
// same. A marker whose call was removed is ignored.
//
// Call Patched only from the workflow's own goroutine, not from goroutines
// the workflow starts: the answer depends on the order of the calls. Inside
// an activity body or a compensation it always answers true and records
// nothing, because activity bodies are not replayed. Without a replay engine
// (for example a bare context in a unit test) it answers true.
//
// The id must be non-empty and at most 200 bytes. An invalid id aborts the
// run without recording a marker; the instance stays running for a later
// run. Patched does not panic and does not advance the activity counters.
func Patched(ctx *WorkflowContext, id string) bool {
	if ctx == nil {
		return true
	}
	if ctx.InActivity() {
		return true
	}
	execCtx := ctx.execCtx
	if execCtx == nil {
		return true
	}
	if len(id) == 0 || len(id) > maxPatchIDBytes {
		slog.Error("invalid patch ID",
			"instance_id", ctx.InstanceID(),
			"patch_id_length", len(id),
		)
		cause := fmt.Errorf("%w: patch ID must be non-empty and at most %d bytes (got %d bytes)",
			ErrInvalidArgument, maxPatchIDBytes, len(id))
		_ = ctx.abortRun(cause)
		return false
	}
	if ctx.abortedErr() != nil {
		// An answer already given stays memoized even when its marker append is
		// what aborted the run. Do not decide a new ID after an abort: writing
		// its marker would be an effect of a run whose outcome is discarded.
		if answer, ok := execCtx.MemoizedPatch(id); ok {
			return answer
		}
		return false
	}

	answer, writeMarker := execCtx.DecidePatch(id)
	if writeMarker {
		if err := execCtx.RecordPatchMarker(id); err != nil {
			// The marker did not commit, so this run cannot be allowed to
			// finish as if the new branch were durable. The answer stays
			// true (and memoized); the engine discards the aborted run and
			// a later run decides again.
			_ = ctx.abortRun(err)
		}
	}
	return answer
}
