// Package romancy provides a durable execution framework for Go.
package romancy

import (
	"errors"
	"fmt"

	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
)

// TerminalError wraps an error to indicate it should not be retried.
// When an activity returns a TerminalError, the workflow will fail
// without attempting any retries.
type TerminalError struct {
	Err error
}

func (e *TerminalError) Error() string {
	return fmt.Sprintf("terminal error: %v", e.Err)
}

func (e *TerminalError) Unwrap() error {
	return e.Err
}

// NewTerminalError creates a new TerminalError wrapping the given error.
func NewTerminalError(err error) *TerminalError {
	return &TerminalError{Err: err}
}

// NewTerminalErrorf creates a new TerminalError with a formatted message.
func NewTerminalErrorf(format string, args ...any) *TerminalError {
	return &TerminalError{Err: fmt.Errorf(format, args...)}
}

// IsTerminalError returns true if the error is or wraps a TerminalError.
func IsTerminalError(err error) bool {
	var terminalErr *TerminalError
	return errors.As(err, &terminalErr)
}

// RetryExhaustedError indicates that all retry attempts have been exhausted.
type RetryExhaustedError struct {
	ActivityName string
	Attempts     int
	LastErr      error
}

func (e *RetryExhaustedError) Error() string {
	return fmt.Sprintf("retry exhausted for activity %q after %d attempts: %v",
		e.ActivityName, e.Attempts, e.LastErr)
}

func (e *RetryExhaustedError) Unwrap() error {
	return e.LastErr
}

// WorkflowCancelledError indicates that a workflow has been cancelled.
type WorkflowCancelledError struct {
	InstanceID string
	Reason     string
}

func (e *WorkflowCancelledError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("workflow %s cancelled: %s", e.InstanceID, e.Reason)
	}
	return fmt.Sprintf("workflow %s cancelled", e.InstanceID)
}

// WorkflowNotFoundError indicates that a workflow instance was not found.
type WorkflowNotFoundError struct {
	InstanceID string
}

func (e *WorkflowNotFoundError) Error() string {
	return fmt.Sprintf("workflow instance %s not found", e.InstanceID)
}

// LockAcquisitionError indicates failure to acquire a workflow lock.
type LockAcquisitionError struct {
	InstanceID string
	WorkerID   string
	Reason     string
}

func (e *LockAcquisitionError) Error() string {
	return fmt.Sprintf("failed to acquire lock for instance %s (worker: %s): %s",
		e.InstanceID, e.WorkerID, e.Reason)
}

// EventTimeoutError indicates that waiting for an event timed out.
type EventTimeoutError struct {
	InstanceID string
	EventType  string
}

func (e *EventTimeoutError) Error() string {
	return fmt.Sprintf("timeout waiting for event %q on instance %s",
		e.EventType, e.InstanceID)
}

// ErrSandboxed indicates an operation forbidden to a sandboxed workflow.
var ErrSandboxed = errors.New("operation forbidden for sandboxed workflow")

// ErrWorkflowAlreadyCompleted indicates an operation on a completed workflow.
var ErrWorkflowAlreadyCompleted = errors.New("workflow already completed")

// ErrWorkflowAlreadyCancelled indicates an operation on a cancelled workflow.
var ErrWorkflowAlreadyCancelled = errors.New("workflow already cancelled")

// ErrWorkflowAlreadyFailed indicates an operation on a failed workflow.
var ErrWorkflowAlreadyFailed = errors.New("workflow already failed")

// ErrInvalidWorkflowState indicates an invalid workflow state transition.
var ErrInvalidWorkflowState = errors.New("invalid workflow state")

// ErrActivityIDConflict indicates duplicate activity IDs in a workflow.
var ErrActivityIDConflict = errors.New("activity ID conflict: duplicate activity ID in workflow")

// ErrDeterminismViolation indicates non-deterministic behavior during replay.
var ErrDeterminismViolation = errors.New("determinism violation during replay")

// ========================================
// SuspendSignal - Unified Workflow Suspension
// ========================================
// Re-exported from internal/replay package to avoid circular dependencies.

// SuspendType represents the type of workflow suspension.
type SuspendType = replay.SuspendType

// SuspendSignal is returned when a workflow needs to suspend execution.
// It implements the error interface for compatibility with Go's error handling,
// but it is NOT an error - it's a control flow signal.
type SuspendSignal = replay.SuspendSignal

const (
	// SuspendForTimer indicates the workflow is waiting for a timer to expire.
	SuspendForTimer = replay.SuspendForTimer
	// SuspendForChannelMessage indicates the workflow is waiting for a channel message (via Receive or WaitEvent).
	SuspendForChannelMessage = replay.SuspendForChannelMessage
	// SuspendForRecur indicates the workflow is recursing with new input.
	SuspendForRecur = replay.SuspendForRecur
)

var (
	// IsSuspendSignal returns true if the error is a SuspendSignal.
	IsSuspendSignal = replay.IsSuspendSignal
	// AsSuspendSignal extracts the SuspendSignal from an error if present.
	AsSuspendSignal = replay.AsSuspendSignal
	// NewTimerSuspend creates a SuspendSignal for timer waiting.
	NewTimerSuspend = replay.NewTimerSuspend
	// NewChannelMessageSuspend creates a SuspendSignal for channel message waiting (via Receive or WaitEvent).
	NewChannelMessageSuspend = replay.NewChannelMessageSuspend
	// NewRecurSuspend creates a SuspendSignal for workflow recursion.
	NewRecurSuspend = replay.NewRecurSuspend
)

// ========================================
// Timeout Errors
// ========================================

// ChannelMessageTimeoutError indicates that waiting for a channel message timed out.
type ChannelMessageTimeoutError struct {
	InstanceID  string
	ChannelName string
}

func (e *ChannelMessageTimeoutError) Error() string {
	return fmt.Sprintf("timeout waiting for channel message on %q (instance: %s)",
		e.ChannelName, e.InstanceID)
}

// ErrChannelNotSubscribed indicates an operation on a channel without subscription.
var ErrChannelNotSubscribed = errors.New("not subscribed to channel")

// ChannelModeConflictError indicates subscribing with a different mode than the channel's established mode.
type ChannelModeConflictError struct {
	Channel       string
	ExistingMode  string
	RequestedMode string
}

func (e *ChannelModeConflictError) Error() string {
	return fmt.Sprintf("channel %q is already configured as %q mode; cannot subscribe with %q mode",
		e.Channel, e.ExistingMode, e.RequestedMode)
}

// ErrGroupNotJoined indicates an operation on a group without membership.
var ErrGroupNotJoined = errors.New("not a member of group")

// ErrWorkflowNotCancellable indicates that the workflow cannot be cancelled.
// This happens when the workflow is already completed, cancelled, failed, or does not exist.
var ErrWorkflowNotCancellable = errors.New("workflow cannot be cancelled")

// ErrInstanceAlreadyExists indicates that a workflow was started with an
// instance ID that already exists. Starting the same instance ID twice
// results in a single instance, which makes it usable as an idempotency key.
var ErrInstanceAlreadyExists = storage.ErrInstanceAlreadyExists

// ErrLockNotHeld indicates that a worker lost the instance's lock while
// running (the lease expired and another worker acquired it, or the lock was
// released): the run is aborted instead of writing over the new owner's.
var ErrLockNotHeld = storage.ErrLockNotHeld

// ErrActorNameTaken is returned (wrapped) by RegisterName when the name is
// bound to another instance.
var ErrActorNameTaken = storage.ErrActorNameTaken

// ErrTaskConflict is returned by CompleteTask and FailTask when the caller
// is not the task's claimant or the task is no longer claimed.
var ErrTaskConflict = storage.ErrTaskConflict

// ErrTaskNotFound is returned (wrapped) when a task ID does not exist.
var ErrTaskNotFound = storage.ErrTaskNotFound

// ErrFSConflict is returned by FSWrite and FSDelete when expectedVersion
// does not match the stored version.
var ErrFSConflict = storage.ErrFSConflict

// ErrNotOwner is returned (wrapped) when a workflow revokes a capability it
// did not issue, or unregisters a name another instance holds.
var ErrNotOwner = storage.ErrNotOwner

// ErrCursorNotFound is returned by ReadChannelSince when the cursor message
// no longer exists (it was consumed or cleaned up). ReadChannelAfter takes
// the numeric message ID instead and keeps working after a deletion.
var ErrCursorNotFound = storage.ErrCursorNotFound

// ErrInvalidArgument is returned (wrapped) when a kernel primitive rejects
// its arguments before touching storage (an empty name, an unknown kind, a
// payload that cannot be encoded). Like the other kernel errors, it is
// recorded as the outcome of the step.
var ErrInvalidArgument = errors.New("invalid argument")

// ErrAppNotRunning is returned by operations accepted only while the app is
// running: before Start, or once Shutdown has begun.
var ErrAppNotRunning = errors.New("app is not running")

// errStopping stops a run at new work once Shutdown has begun. It is a
// cause, not an outcome: the run is aborted and the instance is left for a
// later run.
var errStopping = errors.New("worker is shutting down")

// ErrRunAborted matches the error of a run that stopped without an outcome:
// a step hit a storage error, the run lost its lock, or the worker is shutting
// down. Nothing of the failed step is recorded; the instance stays running
// and a later run executes the step again. Once a run is aborted, every
// further step, activity and receive of that run returns the same error, so
// swallowing it does not let the run go on.
var ErrRunAborted = replay.ErrRunAborted

// RunAbortedError is the error an aborted run's steps return. Its Cause is
// the storage error, ErrLockNotHeld or the context error that stopped it.
type RunAbortedError = replay.AbortError

// ErrSourceHashMismatch indicates that an instance was started under another
// version of the workflow's source than the one this worker has registered.
// The instance is left for a worker that has its version of the code.
var ErrSourceHashMismatch = errors.New("workflow source hash mismatch")
