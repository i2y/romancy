package romancy

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"

	"github.com/i2y/romancy/internal/storage"
)

// Child workflows. A workflow starts a child with StartChild and waits for
// it with the handle's Result; ExecuteChild is the two in one call. The wait
// is built on the actor monitors: StartChild registers a monitor on the
// child whose channel encodes what happens when the parent ends first —
// "romancy.link.<childID>" cancels the child with the parent (the default),
// "romancy.watch.<childID>" lets it run (WithChildDetached). Channel names
// starting with "romancy." are reserved for the framework.

// childWatchChannelPrefix begins the monitor channel of a detached child.
// The link prefix lives in the storage package, which selects the monitors
// by it.
const childWatchChannelPrefix = "romancy.watch."

// ErrChildWorkflowFailed matches the error Result returns for a child that
// failed.
var ErrChildWorkflowFailed = errors.New("child workflow failed")

// ErrChildWorkflowCancelled matches the error Result returns for a child
// that was cancelled.
var ErrChildWorkflowCancelled = errors.New("child workflow cancelled")

// ChildWorkflowError is the error Result returns for a child that failed or
// was cancelled.
type ChildWorkflowError struct {
	InstanceID string
	Status     string // "failed" or "cancelled"
	Message    string // the child's error message, when it failed
}

// Error returns the child's failure in one line.
func (e *ChildWorkflowError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("child workflow %s %s: %s", e.InstanceID, e.Status, e.Message)
	}
	return fmt.Sprintf("child workflow %s %s", e.InstanceID, e.Status)
}

// Unwrap returns ErrChildWorkflowCancelled for a cancelled child and
// ErrChildWorkflowFailed otherwise.
func (e *ChildWorkflowError) Unwrap() error {
	if e.Status == string(storage.StatusCancelled) {
		return ErrChildWorkflowCancelled
	}
	return ErrChildWorkflowFailed
}

// ChildWorkflow is a child workflow started by StartChild.
type ChildWorkflow[O any] struct {
	instanceID string
	channel    string

	// The outcome of the first Result call, so a second call of the same
	// run returns it without waiting again. A replay builds a new handle
	// whose steps replay from history instead.
	mu     sync.Mutex
	done   bool
	output O
	err    error
}

// InstanceID returns the child's instance ID.
func (c *ChildWorkflow[O]) InstanceID() string {
	return c.instanceID
}

// ChildOption configures StartChild and ExecuteChild.
type ChildOption func(*childOptions)

type childOptions struct {
	instanceID string
	detached   bool
}

// WithChildInstanceID sets the child's instance ID (otherwise a new UUID).
// If an instance with that ID exists, StartChild returns an error matching
// ErrInstanceAlreadyExists.
func WithChildInstanceID(id string) ChildOption {
	return func(o *childOptions) {
		o.instanceID = id
	}
}

// WithChildDetached lets the child keep running when the parent ends. The
// parent can still wait for it with Result.
func WithChildDetached() ChildOption {
	return func(o *childOptions) {
		o.detached = true
	}
}

// StartChild starts wf as a child of the calling workflow and returns its
// handle. From workflow code it is a recorded step: a replay returns the
// same child without starting another one. Unless WithChildDetached is
// given, the child is cancelled when the parent ends (completes, fails or
// is cancelled) before the child does.
func StartChild[I, O any](ctx *WorkflowContext, wf Workflow[I, O], input I, opts ...ChildOption) (*ChildWorkflow[O], error) {
	options := childOptions{}
	for _, opt := range opts {
		opt(&options)
	}
	childID, err := runEffect(ctx, "romancy.start_child", func(tx *WorkflowContext) (string, error) {
		return startChildInstance(tx, wf, input, &options)
	})
	if err != nil {
		return nil, err
	}
	prefix := storage.LinkedMonitorChannelPrefix
	if options.detached {
		prefix = childWatchChannelPrefix
	}
	return &ChildWorkflow[O]{instanceID: childID, channel: prefix + childID}, nil
}

// ExecuteChild starts a child and waits for its result (StartChild followed
// by Result).
func ExecuteChild[I, O any](ctx *WorkflowContext, wf Workflow[I, O], input I, opts ...ChildOption) (O, error) {
	var zero O
	child, err := StartChild(ctx, wf, input, opts...)
	if err != nil {
		return zero, err
	}
	return child.Result(ctx)
}

// startChildInstance is the effect of the romancy.start_child step: create
// the child row, running and unlocked so a resumption poll of any worker
// that runs the workflow picks it up after the commit, and register the
// parent's monitor on it, in the step's one transaction.
func startChildInstance[I, O any](ctx *WorkflowContext, wf Workflow[I, O], input I, options *childOptions) (string, error) {
	s := ctx.Storage()
	if s == nil {
		return "", fmt.Errorf("storage not available")
	}
	inputData, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("%w: failed to serialize child input: %v", ErrInvalidArgument, err)
	}
	childID := options.instanceID
	if childID == "" {
		childID = uuid.New().String()
	}

	app := ctx.App()
	if app == nil {
		return "", fmt.Errorf("starting a child workflow needs the workflow's app")
	}
	instance, err := app.buildInstance(ctx.Context(), wf.Name(), json.RawMessage(inputData), &startOptions{instanceID: childID})
	if err != nil {
		return "", err
	}
	// The parent is the calling workflow even though its context is not in
	// the run's context chain, and a sandboxed parent's child is sandboxed.
	instance.ParentInstanceID = ctx.InstanceID()

	prefix := storage.LinkedMonitorChannelPrefix
	if options.detached {
		prefix = childWatchChannelPrefix
	}
	downChannel := fmt.Sprintf("%s%s:%s", prefix, childID, ctx.InstanceID())
	if err := createWatchedInstance(ctx, app, instance, downChannel); err != nil {
		// A duplicate ID is an outcome of the step (recorded, restored on
		// replay); any other error aborts the run unrecorded.
		return "", err
	}
	return childID, nil
}

// createWatchedInstance creates an instance row unlocked, registers the
// calling workflow's monitor on it, and wakes the resumption poll after the
// surrounding transaction commits. It is the shared effect of StartChild and
// of a schedule starting a run: the row commits or rolls back with the
// recorded effect, after which any worker that runs its workflow claims it.
func createWatchedInstance(ctx *WorkflowContext, app *App, instance *storage.WorkflowInstance, downChannel string) error {
	s := ctx.Storage()
	if s == nil {
		return fmt.Errorf("storage not available")
	}
	if err := s.CreateInstance(ctx.Context(), instance); err != nil {
		return err
	}
	if err := s.MonitorActor(ctx.Context(), ctx.InstanceID(), instance.InstanceID, downChannel); err != nil {
		return err
	}
	if s.InTransaction(ctx.Context()) {
		if err := s.RegisterPostCommitCallback(ctx.Context(), func() error {
			app.WakeResumption()
			return nil
		}); err != nil {
			return err
		}
	} else {
		app.WakeResumption()
	}
	return nil
}

// childOutcome is the recorded outcome of the romancy.child_result step.
type childOutcome struct {
	Status  string          `json:"status"`
	Output  json.RawMessage `json:"output,omitempty"`
	Message string          `json:"message,omitempty"`
}

// childDown is the DOWN message of the child's monitor.
type childDown struct {
	Type   string `json:"type"`
	Actor  string `json:"actor"`
	Status string `json:"status"`
}

// Result waits until the child ends and returns its result. The wait is
// durable, like Receive: the parent suspends and resumes when the child
// ends. It must be called from workflow code. A child that failed returns a
// *ChildWorkflowError matching ErrChildWorkflowFailed, one that was
// cancelled a *ChildWorkflowError matching ErrChildWorkflowCancelled.
// Calling Result again returns the same outcome.
func (c *ChildWorkflow[O]) Result(ctx *WorkflowContext) (O, error) {
	c.mu.Lock()
	if c.done {
		output, err := c.output, c.err
		c.mu.Unlock()
		return output, err
	}
	c.mu.Unlock()

	var zero O

	// Wait for the monitor's DOWN on this instance's direct channel of the
	// child's logical channel. The channel is a mailbox: a child that ended
	// before this subscribe is still seen at once.
	if err := Subscribe(ctx, c.channel, ModeDirect); err != nil {
		return zero, err
	}
	if _, err := Receive[childDown](ctx, c.channel); err != nil {
		return zero, err
	}
	if err := Unsubscribe(ctx, c.channel); err != nil {
		return zero, err
	}

	outcome, err := runStep(ctx, "romancy.child_result", func(tx *WorkflowContext) (childOutcome, error) {
		return readChildOutcome(tx, c.instanceID)
	})
	if err != nil {
		return zero, err
	}

	output, resultErr := decodeChildOutcome[O](c.instanceID, outcome)
	c.mu.Lock()
	c.done = true
	c.output, c.err = output, resultErr
	c.mu.Unlock()
	return output, resultErr
}

// readChildOutcome reads the ended child's status, output and failure
// message for the romancy.child_result step.
func readChildOutcome(ctx *WorkflowContext, childID string) (childOutcome, error) {
	s := ctx.Storage()
	if s == nil {
		return childOutcome{}, fmt.Errorf("storage not available")
	}
	inst, err := s.GetInstance(ctx.Context(), childID)
	if err != nil {
		return childOutcome{}, err
	}
	if inst == nil {
		return childOutcome{}, fmt.Errorf("child instance %s not found", childID)
	}
	outcome := childOutcome{Status: string(inst.Status)}
	if len(inst.OutputData) > 0 {
		outcome.Output = json.RawMessage(inst.OutputData)
	}
	if inst.Status == storage.StatusFailed {
		outcome.Message = getWorkflowErrorFromHistory(ctx.Context(), s, childID)
	}
	return outcome, nil
}

// decodeChildOutcome turns the recorded outcome into the child's result or
// its error.
func decodeChildOutcome[O any](childID string, outcome childOutcome) (O, error) {
	var output O
	switch outcome.Status {
	case string(storage.StatusCompleted):
		if len(outcome.Output) > 0 {
			if err := json.Unmarshal(outcome.Output, &output); err != nil {
				return output, fmt.Errorf("failed to deserialize the output of child workflow %s: %w", childID, err)
			}
		}
		return output, nil
	default:
		return output, &ChildWorkflowError{
			InstanceID: childID,
			Status:     outcome.Status,
			Message:    outcome.Message,
		}
	}
}
