package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/i2y/romancy/internal/cron"
	"github.com/i2y/romancy/internal/storage"
)

// Schedules start runs of a workflow at the times of a cron expression or a
// fixed interval. A schedule is itself one instance of the built-in workflow
// "romancy.schedule"; it keeps its state in that instance's input with Recur,
// so the workers that share the database continue it after a restart.
//
// PauseSchedule, ResumeSchedule, UpdateSchedule and TriggerSchedule return
// after the schedule has applied the control and stored the state that has it:
// they send a request to the schedule and wait for its answer, so give their
// ctx a deadline when the wait must be bounded. DescribeSchedule called after
// one of them returns shows the change. DeleteSchedule returns once the
// schedule is gone.

const (
	scheduleWorkflowName = "romancy.schedule"
	scheduleChannel      = "romancy.schedule"
)

// Schedule describes when a schedule starts runs of a workflow, and what it starts.
type Schedule struct {
	ID        string `json:"id"`                  // unique among the schedules that exist; at most 200 bytes
	Workflow  string `json:"workflow"`            // the name of the workflow to run
	Framework string `json:"framework,omitempty"` // the runtime that runs it: FrameworkGo (default), FrameworkPython, FrameworkRuby
	Input     any    `json:"input,omitempty"`     // the input of every run, serialized to JSON; Describe returns it as json.RawMessage

	// When to fire: exactly one of Cron and Every.
	Cron     string        `json:"cron,omitempty"`      // five fields (minute hour day-of-month month day-of-week) or a descriptor such as @daily
	TimeZone string        `json:"time_zone,omitempty"` // the IANA time zone Cron is read in; "" means UTC. Only with Cron.
	Every    time.Duration `json:"every,omitempty"`     // fire at the Unix epoch plus Offset plus every multiple of Every; at least 1s
	Offset   time.Duration `json:"offset,omitempty"`    // 0 <= Offset < Every. Only with Every.

	Overlap       OverlapPolicy `json:"overlap,omitempty"`        // what a fire does while a run the schedule started is still running
	CatchupWindow time.Duration `json:"catchup_window,omitempty"` // how late a fire may still start; 0 means no limit, otherwise at least 10s
	Paused        bool          `json:"paused,omitempty"`         // a paused schedule starts no runs on its own
	Note          string        `json:"note,omitempty"`           // free text, for example why the schedule is paused
}

// OverlapPolicy says what a fire does while a run the schedule started is still running.
type OverlapPolicy string

const (
	// OverlapSkip is the default: the fire starts nothing.
	OverlapSkip OverlapPolicy = "skip"
	// OverlapBufferOne starts the fire when the running runs have ended; at most one waits.
	OverlapBufferOne OverlapPolicy = "buffer_one"
	// OverlapAllowAll starts the fire anyway.
	OverlapAllowAll OverlapPolicy = "allow_all"
	// OverlapCancelOther keeps the fire waiting, asks the running runs to
	// cancel, and starts the fire after they have ended.
	OverlapCancelOther OverlapPolicy = "cancel_other"
)

// ScheduleRun is a run a schedule started.
type ScheduleRun struct {
	InstanceID string    `json:"instance_id"`
	FireTime   time.Time `json:"fire_time"` // the time it was due (for a triggered run, the time of the trigger)
	StartedAt  time.Time `json:"started_at"`
	Triggered  bool      `json:"triggered"` // started by TriggerSchedule
}

// ScheduleDescription is a schedule's definition and state.
type ScheduleDescription struct {
	Schedule   Schedule      `json:"schedule"`    // the definition as last applied
	InstanceID string        `json:"instance_id"` // the instance of the schedule's own workflow
	CreatedAt  time.Time     `json:"created_at"`
	UpdatedAt  time.Time     `json:"updated_at"` // when the definition or the pause state last changed
	NextFires  []time.Time   `json:"next_fires"` // up to five upcoming fire times after now; empty when paused
	Running    []string      `json:"running"`    // runs it started that had not ended when it last looked
	Recent     []ScheduleRun `json:"recent"`     // the last ten runs it started, oldest first
	Skipped    int64         `json:"skipped"`    // fires not started because of the overlap policy
	Missed     int64         `json:"missed"`     // fires not started because the schedule did not run at the time
}

// ErrScheduleExists is returned when a schedule ID is already in use by a live schedule.
var ErrScheduleExists = errors.New("schedule already exists")

// ErrScheduleNotFound is returned when a schedule does not exist or its instance has ended.
var ErrScheduleNotFound = errors.New("schedule not found")

// scheduleDefinition is a schedule definition as the workflow's state stores
// it. Input is the input as JSON, or empty when the schedule has no input;
// encoding/json writes it as raw JSON rather than as a base64 string.
type scheduleDefinition struct {
	ID            string          `json:"id"`
	Workflow      string          `json:"workflow"`
	Framework     string          `json:"framework"`
	Input         json.RawMessage `json:"input,omitempty"`
	Cron          string          `json:"cron"`
	TimeZone      string          `json:"time_zone"`
	Every         time.Duration   `json:"every"`
	Offset        time.Duration   `json:"offset"`
	Overlap       OverlapPolicy   `json:"overlap"`
	CatchupWindow time.Duration   `json:"catchup_window"`
	Paused        bool            `json:"paused"`
	Note          string          `json:"note"`
}

// scheduleState is the input of the schedule workflow. Recur carries it from
// iteration to iteration, so it is also the source DescribeSchedule reads.
type scheduleState struct {
	Definition   scheduleDefinition              `json:"definition"`
	CreatedAt    time.Time                       `json:"created_at"`
	UpdatedAt    time.Time                       `json:"updated_at"`
	LastFire     time.Time                       `json:"last_fire"`
	Running      []string                        `json:"running"`
	BufferedFire *time.Time                      `json:"buffered_fire"`
	Recent       []ScheduleRun                   `json:"recent"`
	Skipped      int64                           `json:"skipped"`
	Missed       int64                           `json:"missed"`
	Replies      []pendingReply                  `json:"replies,omitempty"`
	Cancelling   map[string]scheduleCancellation `json:"cancelling,omitempty"`
}

// pendingReply is the final answer a control request is owed. It travels in
// the state through the Recur that stores the control's change: the next
// iteration publishes it as a recorded step, then drops it from the state it
// recurs into.
type pendingReply struct {
	ReplyChannel string `json:"reply_channel"`
	RequestID    string `json:"request_id"`
	Outcome      string `json:"outcome"` // done or rejected
	Reason       string `json:"reason,omitempty"`
}

// scheduleCancellation is the retry state of one run cancellation requested
// by the cancel_other overlap policy. Backoff is the wait after the next
// failed attempt; it starts at one second and doubles up to thirty seconds.
type scheduleCancellation struct {
	NextRetry time.Time     `json:"next_retry"`
	Backoff   time.Duration `json:"backoff"`
}

// schedulePolicyBuffersFire reports whether the policy uses BufferedFire.
func schedulePolicyBuffersFire(policy OverlapPolicy) bool {
	return policy == OverlapBufferOne || policy == OverlapCancelOther
}

// requestCancellation adds one run to the cancellation retry state, unless
// it is already there.
func (state *scheduleState) requestCancellation(id string, now time.Time) {
	if state.Cancelling == nil {
		state.Cancelling = make(map[string]scheduleCancellation)
	}
	if _, ok := state.Cancelling[id]; !ok {
		state.Cancelling[id] = scheduleCancellation{NextRetry: now, Backoff: scheduleCancelInitialBackoff}
	}
}

// requestCancellationForRunning adds every running run that is not already
// being cancelled to the cancellation retry state.
func (state *scheduleState) requestCancellationForRunning(now time.Time) {
	for _, id := range state.Running {
		state.requestCancellation(id, now)
	}
}

// removeRunning drops a run whose DOWN arrived, together with any cancel
// retry state it had.
func (state *scheduleState) removeRunning(id string) bool {
	for i, running := range state.Running {
		if running == id {
			state.Running = append(state.Running[:i], state.Running[i+1:]...)
			delete(state.Cancelling, id)
			return true
		}
	}
	return false
}

// validateSchedule validates and normalizes a definition. The normalized
// input is empty only when Schedule.Input is nil, so the empty input of a
// run of another framework survives the state's JSON round trip (omitempty
// above keeps it empty rather than turning it into JSON null).
func validateSchedule(s Schedule) (scheduleDefinition, error) {
	invalid := func(format string, args ...any) (scheduleDefinition, error) {
		return scheduleDefinition{}, fmt.Errorf("%w: %s", ErrInvalidArgument, fmt.Sprintf(format, args...))
	}
	if s.ID == "" {
		return invalid("empty schedule ID")
	}
	if len(s.ID) > 200 {
		return invalid("schedule ID is %d bytes, at most 200", len(s.ID))
	}
	if s.Workflow == "" {
		return invalid("empty workflow")
	}
	framework := s.Framework
	if framework == "" {
		framework = FrameworkGo
	}
	switch framework {
	case FrameworkGo, FrameworkPython, FrameworkRuby:
	default:
		return invalid("unknown framework %q", framework)
	}
	overlap := s.Overlap
	if overlap == "" {
		overlap = OverlapSkip
	}
	switch overlap {
	case OverlapSkip, OverlapBufferOne, OverlapAllowAll, OverlapCancelOther:
	default:
		return invalid("unknown overlap policy %q", overlap)
	}
	hasCron := s.Cron != ""
	hasEvery := s.Every != 0
	if hasCron == hasEvery {
		return invalid("exactly one of cron and every is required")
	}
	if hasCron {
		if _, err := cron.Parse(s.Cron); err != nil {
			return invalid("invalid cron expression: %v", err)
		}
		if s.TimeZone != "" {
			if _, err := time.LoadLocation(s.TimeZone); err != nil {
				return invalid("invalid time zone: %v", err)
			}
		}
		if s.Offset != 0 {
			return invalid("offset requires every, not cron")
		}
	} else {
		if s.TimeZone != "" {
			return invalid("time zone requires cron, not every")
		}
		if s.Every < time.Second {
			return invalid("every is %v, at least 1s", s.Every)
		}
		if s.Offset < 0 || s.Offset >= s.Every {
			return invalid("offset %v is outside [0, %v)", s.Offset, s.Every)
		}
	}
	if s.CatchupWindow < 0 || (s.CatchupWindow != 0 && s.CatchupWindow < 10*time.Second) {
		return invalid("catch-up window is %v, zero or at least 10s", s.CatchupWindow)
	}
	var input json.RawMessage
	if s.Input != nil {
		raw, err := json.Marshal(s.Input)
		if err != nil {
			return invalid("input does not serialize: %v", err)
		}
		input = json.RawMessage(raw)
	}
	return scheduleDefinition{
		ID: s.ID, Workflow: s.Workflow, Framework: framework, Input: input,
		Cron: s.Cron, TimeZone: s.TimeZone, Every: s.Every, Offset: s.Offset,
		Overlap: overlap, CatchupWindow: s.CatchupWindow, Paused: s.Paused, Note: s.Note,
	}, nil
}

func scheduleActorName(id string) string  { return "romancy.schedule:" + id }
func scheduleWorkflowID(id string) string { return "romancy.schedule:" + id + ":" + uuid.NewString() }
func scheduleNotFound(id string) error    { return fmt.Errorf("%w: %s", ErrScheduleNotFound, id) }
func scheduleExistsError(id string) error { return fmt.Errorf("%w: %s", ErrScheduleExists, id) }
func beginScheduleWork(app *App) bool     { _, ok := app.beginEventWork(); return ok }
func endScheduleWork(app *App)            { app.eventWG.Done() }

// CreateSchedule creates a schedule. Its instance is committed unlocked with
// the actor name "romancy.schedule:{id}"; the resumption poll claims it at
// once on any worker that shares the database.
func CreateSchedule(ctx context.Context, app *App, s Schedule) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	def, err := validateSchedule(s)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	state := scheduleState{
		Definition: def,
		CreatedAt:  now,
		UpdatedAt:  now,
		LastFire:   now,
	}
	inputData, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("failed to serialize schedule state: %w", err)
	}
	instanceID := scheduleWorkflowID(def.ID)
	instance := &storage.WorkflowInstance{
		InstanceID:   instanceID,
		WorkflowName: scheduleWorkflowName,
		Framework:    FrameworkGo,
		Status:       storage.StatusRunning,
		InputData:    inputData,
		StartedAt:    now,
		UpdatedAt:    now,
	}
	name := scheduleActorName(def.ID)
	txCtx, err := app.storage.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	rollback := func(err error) error {
		_ = app.storage.RollbackTransaction(txCtx)
		return err
	}

	// Write first: on SQLite a transaction that reads and only then writes
	// can fail to upgrade its read snapshot while another worker commits.
	if err := app.storage.CreateInstance(txCtx, instance); err != nil {
		return rollback(err)
	}

	// A name of an ended (or vanished) schedule is stale: delete it as that
	// instance, then take the name. A live holder owns the ID.
	holder, err := app.storage.WhereisActor(txCtx, name)
	if err != nil {
		return rollback(fmt.Errorf("failed to look up schedule name: %w", err))
	}
	if holder != "" {
		held, err := app.storage.GetInstance(txCtx, holder)
		if err != nil {
			return rollback(fmt.Errorf("failed to inspect schedule name holder: %w", err))
		}
		if held != nil && !storage.IsTerminalStatus(held.Status) {
			return rollback(scheduleExistsError(def.ID))
		}
		if err := app.storage.UnregisterOwnActorName(txCtx, name, holder); err != nil {
			return rollback(fmt.Errorf("failed to remove stale schedule name: %w", err))
		}
	}
	if err := app.storage.RegisterActorName(txCtx, name, instanceID, FrameworkGo); err != nil {
		if errors.Is(err, storage.ErrActorNameTaken) {
			return rollback(scheduleExistsError(def.ID))
		}
		return rollback(fmt.Errorf("failed to register schedule name: %w", err))
	}
	if err := app.storage.CommitTransaction(txCtx); err != nil {
		return err
	}
	app.WakeResumption()
	return nil
}

// findScheduleInstance resolves the schedule ID through its actor name. A
// terminal (or missing) instance is no schedule, even while its stale name
// is still waiting for the end-of-instance cleanup.
func findScheduleInstance(ctx context.Context, app *App, id string) (*storage.WorkflowInstance, error) {
	instanceID, err := app.storage.WhereisActor(ctx, scheduleActorName(id))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve schedule %s: %w", id, err)
	}
	if instanceID == "" {
		return nil, scheduleNotFound(id)
	}
	instance, err := app.storage.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to read schedule %s: %w", id, err)
	}
	if instance == nil || storage.IsTerminalStatus(instance.Status) {
		return nil, scheduleNotFound(id)
	}
	return instance, nil
}

type scheduleControlMessage struct {
	Type       string              `json:"type"`
	Note       string              `json:"note,omitempty"`
	Definition *scheduleDefinition `json:"definition,omitempty"`
	Actor      string              `json:"actor,omitempty"`
	Status     string              `json:"status,omitempty"`
}

func sendScheduleControl(ctx context.Context, app *App, id string, msg scheduleControlMessage) error {
	return sendScheduleControlWithRequestID(ctx, app, id, msg, uuid.NewString())
}

// sendScheduleControlWithRequestID sends a control as one request on the
// schedule's direct channel and waits for the schedule's answer. The fixed
// request ID form exists so tests can find the reply channel.
func sendScheduleControlWithRequestID(ctx context.Context, app *App, id string, msg scheduleControlMessage, requestID string) error {
	instance, err := findScheduleInstance(ctx, app, id)
	if err != nil {
		return err
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("%w: failed to serialize schedule control: %w", ErrInvalidArgument, err)
	}
	_, err = requestOnChannel[struct{}](ctx, app, instance.InstanceID, "schedule."+msg.Type, scheduleChannel, data, requestID)
	if err == nil {
		return nil
	}
	var notFound *WorkflowNotFoundError
	if errors.As(err, &notFound) || errors.Is(err, ErrWorkflowAlreadyCompleted) ||
		errors.Is(err, ErrWorkflowAlreadyFailed) || errors.Is(err, ErrWorkflowAlreadyCancelled) ||
		errors.Is(err, ErrRequestUnanswered) {
		return scheduleNotFound(id)
	}
	return err
}

// UpdateSchedule replaces the definition of s.ID. It returns after the
// schedule has applied the update and stored the state that has it, so give
// ctx a deadline when the wait must be bounded. An update the schedule
// rejects returns an error matching ErrRequestRejected.
func UpdateSchedule(ctx context.Context, app *App, s Schedule) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	def, err := validateSchedule(s)
	if err != nil {
		return err
	}
	return sendScheduleControl(ctx, app, s.ID, scheduleControlMessage{Type: "update", Definition: &def})
}

// PauseSchedule pauses a schedule. It returns after the schedule has stored
// the paused state, so give ctx a deadline when the wait must be bounded.
func PauseSchedule(ctx context.Context, app *App, id, note string) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	return sendScheduleControl(ctx, app, id, scheduleControlMessage{Type: "pause", Note: note})
}

// ResumeSchedule resumes a paused schedule. It returns after the schedule
// has stored the resumed state, so give ctx a deadline when the wait must be
// bounded. Fires that came during the pause are not started or counted: the
// schedule continues from the time of the resume.
func ResumeSchedule(ctx context.Context, app *App, id, note string) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	return sendScheduleControl(ctx, app, id, scheduleControlMessage{Type: "resume", Note: note})
}

// TriggerSchedule starts a run of a schedule now, whatever its overlap
// policy and pause state. It returns after the schedule has stored the state
// that has the run in Running and Recent, so give ctx a deadline when the
// wait must be bounded.
func TriggerSchedule(ctx context.Context, app *App, id string) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	return sendScheduleControl(ctx, app, id, scheduleControlMessage{Type: "trigger"})
}

// DeleteSchedule cancels the schedule's instance and returns once the
// schedule is gone. The runs it started keep running. If a run of the
// schedule's own workflow briefly holds its lock, the cancel is retried
// every 50 ms for up to 30 seconds.
func DeleteSchedule(ctx context.Context, app *App, id string) error {
	if !beginScheduleWork(app) {
		return ErrAppNotRunning
	}
	defer endScheduleWork(app)
	instance, err := findScheduleInstance(ctx, app, id)
	if err != nil {
		return err
	}
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		err := app.cancelWorkflow(ctx, instance.InstanceID, "delete schedule "+id)
		if !errors.Is(err, errWorkflowLockedByAnotherWorker) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out deleting schedule %s: %w", id, errWorkflowLockedByAnotherWorker)
		case <-tick.C:
		}
	}
}

// DescribeSchedule reads a schedule's state as of its last Recur and
// computes up to five fire times after now.
func DescribeSchedule(ctx context.Context, app *App, id string) (*ScheduleDescription, error) {
	if !beginScheduleWork(app) {
		return nil, ErrAppNotRunning
	}
	defer endScheduleWork(app)
	instance, err := findScheduleInstance(ctx, app, id)
	if err != nil {
		return nil, err
	}
	state, err := decodeScheduleState(instance.InputData)
	if err != nil {
		return nil, fmt.Errorf("failed to read schedule %s: %w", id, err)
	}
	return describeScheduleState(instance.InstanceID, state, time.Now().UTC())
}

func decodeScheduleState(data []byte) (scheduleState, error) {
	var state scheduleState
	if err := json.Unmarshal(data, &state); err != nil {
		return scheduleState{}, err
	}
	return state, nil
}

func describeScheduleState(instanceID string, state scheduleState, now time.Time) (*ScheduleDescription, error) {
	def := state.Definition
	var input any
	if len(def.Input) > 0 {
		input = append(json.RawMessage(nil), def.Input...)
	}
	desc := &ScheduleDescription{
		Schedule: Schedule{
			ID: def.ID, Workflow: def.Workflow, Framework: def.Framework, Input: input,
			Cron: def.Cron, TimeZone: def.TimeZone, Every: def.Every, Offset: def.Offset,
			Overlap: def.Overlap, CatchupWindow: def.CatchupWindow, Paused: def.Paused, Note: def.Note,
		},
		InstanceID: instanceID,
		CreatedAt:  state.CreatedAt,
		UpdatedAt:  state.UpdatedAt,
		Running:    append([]string(nil), state.Running...),
		Recent:     append([]ScheduleRun(nil), state.Recent...),
		Skipped:    state.Skipped,
		Missed:     state.Missed,
	}
	if !def.Paused {
		cursor := now
		for len(desc.NextFires) < 5 {
			next, ok, err := firstScheduleFireAfter(def, cursor)
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			desc.NextFires = append(desc.NextFires, next)
			cursor = next
		}
	}
	return desc, nil
}

// ListSchedules lists the live schedules ordered by ID.
func ListSchedules(ctx context.Context, app *App) ([]*ScheduleDescription, error) {
	if !beginScheduleWork(app) {
		return nil, ErrAppNotRunning
	}
	defer endScheduleWork(app)
	var out []*ScheduleDescription
	pageToken := ""
	for {
		result, err := app.storage.ListInstances(ctx, storage.ListInstancesOptions{
			WorkflowNameFilter: scheduleWorkflowName,
			Limit:              100,
			PageToken:          pageToken,
		})
		if err != nil {
			return nil, err
		}
		for _, instance := range result.Instances {
			// The workflow-name filter is a partial match.
			if instance.WorkflowName != scheduleWorkflowName || storage.IsTerminalStatus(instance.Status) {
				continue
			}
			full, err := app.storage.GetInstance(ctx, instance.InstanceID)
			if err != nil {
				return nil, err
			}
			if full == nil || storage.IsTerminalStatus(full.Status) {
				continue
			}
			state, err := decodeScheduleState(full.InputData)
			if err != nil {
				return nil, fmt.Errorf("failed to read schedule instance %s: %w", full.InstanceID, err)
			}
			desc, err := describeScheduleState(full.InstanceID, state, time.Now().UTC())
			if err != nil {
				return nil, err
			}
			out = append(out, desc)
		}
		if !result.HasMore {
			break
		}
		pageToken = result.NextPageToken
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Schedule.ID < out[j].Schedule.ID })
	return out, nil
}

// firstScheduleFireAfter answers the first fire time strictly after t. Every
// is arithmetic on the epoch sequence; Cron delegates the wall-clock and DST
// rules to internal/cron in the schedule's time zone.
func firstScheduleFireAfter(def scheduleDefinition, t time.Time) (time.Time, bool, error) {
	t = t.UTC()
	if def.Cron != "" {
		expr, err := cron.Parse(def.Cron)
		if err != nil {
			return time.Time{}, false, err
		}
		loc := time.UTC
		if def.TimeZone != "" {
			loaded, err := time.LoadLocation(def.TimeZone)
			if err != nil {
				return time.Time{}, false, err
			}
			loc = loaded
		}
		next, ok := expr.Next(t, loc)
		return next.UTC(), ok, nil
	}
	every := int64(def.Every)
	if every <= 0 {
		return time.Time{}, false, fmt.Errorf("invalid every duration %v", def.Every)
	}
	base := int64(def.Offset)
	diff := t.UnixNano() - base
	// floor division: the sequence extends into negative time too, and Go's
	// integer division truncates toward zero.
	q := floorDivPositive(diff, every)
	fire := base + (q+1)*every
	return time.Unix(0, fire).UTC(), true, nil
}

// floorDivPositive is floor division for a positive divisor. Go's quotient
// truncates toward zero, which is one too high for negative nonmultiples.
func floorDivPositive(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}

type scheduleDueTimes struct {
	latest time.Time
	count  int64
}

func dueScheduleFireTimes(def scheduleDefinition, lastFire, now time.Time) (scheduleDueTimes, error) {
	if def.Cron == "" {
		first, _, err := firstScheduleFireAfter(def, lastFire)
		if err != nil {
			return scheduleDueTimes{}, err
		}
		if first.After(now) {
			return scheduleDueTimes{}, nil
		}
		every := int64(def.Every)
		base := int64(def.Offset)
		firstIndex := floorDivPositive(first.UnixNano()-base, every)
		lastIndex := floorDivPositive(now.UnixNano()-base, every)
		return scheduleDueTimes{
			latest: time.Unix(0, base+lastIndex*every).UTC(),
			count:  lastIndex - firstIndex + 1,
		}, nil
	}
	var out scheduleDueTimes
	cursor := lastFire
	for {
		next, ok, err := firstScheduleFireAfter(def, cursor)
		if err != nil || !ok || next.After(now) {
			return out, err
		}
		out.latest = next
		out.count++
		cursor = next
	}
}

// scheduleDuePlan is the pure due-fire decision of one iteration. The
// workflow performs StartFire as its recorded effect and then adds the run
// to State; everything else is already reflected in State.
type scheduleDuePlan struct {
	State     scheduleState
	StartFire time.Time
	Start     bool
	Changed   bool
}

func planScheduleDue(state scheduleState, now time.Time) (scheduleDuePlan, error) {
	times, err := dueScheduleFireTimes(state.Definition, state.LastFire, now)
	if err != nil {
		return scheduleDuePlan{}, err
	}
	return planScheduleDueForTimes(state, now, times), nil
}

func planScheduleDueForTimes(state scheduleState, now time.Time, times scheduleDueTimes) scheduleDuePlan {
	plan := scheduleDuePlan{State: state}
	def := state.Definition
	if def.Paused {
		return plan
	}
	running := len(state.Running) > 0
	if def.Overlap == OverlapCancelOther && state.BufferedFire != nil && !running && times.count > 0 &&
		(def.CatchupWindow == 0 || now.Sub(times.latest) <= def.CatchupWindow) {
		// A newer fire is due as the runs it waited for have ended: it
		// replaces the waiting fire, which would only start to be cancelled.
		plan.State.BufferedFire = nil
		plan.State.Skipped++
	}
	if plan.State.BufferedFire != nil && !running {
		plan.StartFire = *plan.State.BufferedFire
		plan.Start = true
		plan.State.BufferedFire = nil
		plan.Changed = true
		running = true // the buffered run being started counts for the due fire
	}
	if times.count == 0 {
		return plan
	}
	plan.Changed = true
	plan.State.LastFire = now
	plan.State.Missed += times.count - 1
	if def.CatchupWindow != 0 && now.Sub(times.latest) > def.CatchupWindow {
		plan.State.Missed++
		return plan
	}
	switch {
	case !running || def.Overlap == OverlapAllowAll:
		if !plan.Start {
			plan.StartFire = times.latest
			plan.Start = true
		}
	case def.Overlap == OverlapBufferOne:
		if plan.State.BufferedFire == nil {
			buffered := times.latest
			plan.State.BufferedFire = &buffered
		} else {
			plan.State.Skipped++
		}
	case def.Overlap == OverlapCancelOther:
		// A fire that arrives while one is already waiting replaces it; the
		// replaced fire counts as skipped. Every run the schedule started is
		// asked to cancel, including a run that first appeared meanwhile. A
		// buffered fire is never started here: the check above replaced it.
		buffered := times.latest
		if plan.State.BufferedFire != nil {
			plan.State.Skipped++
		}
		plan.State.BufferedFire = &buffered
		plan.State.requestCancellationForRunning(now)
	default:
		plan.State.Skipped++
	}
	return plan
}

// scheduleWorkflow is registered on every app. Its instances need no source
// hash: every romancy worker can continue a schedule.
var scheduleWorkflow = DefineWorkflow(scheduleWorkflowName, func(ctx *WorkflowContext, state scheduleState) (struct{}, error) {
	return struct{}{}, runScheduleWorkflow(ctx, state)
})

func runScheduleWorkflow(ctx *WorkflowContext, state scheduleState) error {
	if err := Subscribe(ctx, scheduleChannel, ModeDirect); err != nil {
		return err
	}
	if len(state.Replies) > 0 {
		if err := publishSchedulePendingReplies(ctx, state.Replies); err != nil {
			return err
		}
		// The input still carries the replies until some later change recurs.
		// A restart before then replays this iteration; the recorded publish
		// steps answer from history instead of publishing again.
		state.Replies = nil
	}
	earlyWakes := 0
	for {
		now, err := scheduleNow(ctx)
		if err != nil {
			return err
		}
		var changed bool
		state, changed, err = applyScheduleDue(ctx, state, now)
		if err != nil {
			return err
		}
		if changed {
			_, err := Recur(ctx, state)
			return err
		}

		var msg *ReceivedMessage[json.RawMessage]
		if timeout, ok := scheduleReceiveTimeout(state, now); ok {
			msg, err = Receive[json.RawMessage](ctx, scheduleChannel, WithReceiveTimeout(timeout))
		} else {
			msg, err = Receive[json.RawMessage](ctx, scheduleChannel)
		}
		if err != nil {
			var timeoutErr *ChannelMessageTimeoutError
			if errors.As(err, &timeoutErr) {
				earlyWakes++
				if earlyWakes >= 3 {
					// The database compared the deadline coarsely and the wake
					// was early. After three such loops archive them away; doing
					// so immediately would only move the wait later.
					_, recurErr := Recur(ctx, state)
					return recurErr
				}
				continue
			}
			return err // usually the suspend signal of the wait itself
		}

		now, err = scheduleNow(ctx)
		if err != nil {
			return err
		}
		changed, err = applyScheduleMessage(ctx, &state, msg.Data, now)
		if err != nil {
			return err
		}
		if changed {
			_, err := Recur(ctx, state)
			return err
		}
		earlyWakes = 0
	}
}

func scheduleNow(ctx *WorkflowContext) (time.Time, error) {
	return runStep(ctx, "romancy.schedule.now", func(tx *WorkflowContext) (time.Time, error) {
		return time.Now().UTC(), nil
	})
}

// publishSchedulePendingReplies answers the control requests carried into
// this iteration. Respond and Reject are recorded effects, so replaying the
// iteration observes their recorded outcomes and cannot publish them again.
func publishSchedulePendingReplies(ctx *WorkflowContext, replies []pendingReply) error {
	for _, reply := range replies {
		var err error
		switch reply.Outcome {
		case "done":
			err = respondRequest(ctx, reply.ReplyChannel, reply.RequestID, struct{}{})
		case "rejected":
			err = rejectRequest(ctx, reply.ReplyChannel, reply.RequestID, reply.Reason)
		default:
			err = fmt.Errorf("unknown pending schedule reply outcome %q", reply.Outcome)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func applyScheduleDue(ctx *WorkflowContext, state scheduleState, now time.Time) (scheduleState, bool, error) {
	if state.Definition.Paused {
		return state, false, nil
	}
	times, err := dueScheduleFireTimes(state.Definition, state.LastFire, now)
	if err != nil {
		return state, false, err
	}
	runningChanged := false
	if len(state.Running) > 0 && (state.BufferedFire != nil || times.count > 0 || len(state.Cancelling) > 0) {
		before := len(state.Running)
		running, err := runStep(ctx, "romancy.schedule.running", func(tx *WorkflowContext) ([]string, error) {
			s := tx.Storage()
			if s == nil {
				return nil, fmt.Errorf("storage not available")
			}
			alive := make([]string, 0, len(state.Running))
			for _, id := range state.Running {
				inst, err := s.GetInstance(tx.Context(), id)
				if err != nil {
					return nil, err
				}
				if inst != nil && !storage.IsTerminalStatus(inst.Status) {
					alive = append(alive, id)
				}
			}
			return alive, nil
		})
		if err != nil {
			return state, false, err
		}
		state.Running = running
		runningChanged = len(running) != before
		if runningChanged {
			alive := make(map[string]bool, len(running))
			for _, id := range running {
				alive[id] = true
			}
			for id := range state.Cancelling {
				if !alive[id] {
					delete(state.Cancelling, id)
				}
			}
		}
	}
	plan := planScheduleDueForTimes(state, now, times)
	if plan.Start {
		if err := startScheduleRun(ctx, &plan.State, plan.StartFire, false); err != nil {
			return state, false, err
		}
	}
	cancelChanged, err := applyDueScheduleCancellations(ctx, &plan.State, now)
	if err != nil {
		return state, false, err
	}
	return plan.State, plan.Changed || runningChanged || cancelChanged, nil
}

func applyScheduleMessage(ctx *WorkflowContext, state *scheduleState, raw json.RawMessage, now time.Time) (bool, error) {
	var wire requestWireMessage
	if err := json.Unmarshal(raw, &wire); err == nil && wire.ID != "" && len(wire.Data) > 0 {
		return applyScheduleControlRequest(ctx, state, wire, now)
	}

	var msg scheduleControlMessage
	if err := json.Unmarshal(raw, &msg); err == nil && msg.Type == "DOWN" && msg.Actor != "" {
		return state.removeRunning(msg.Actor), nil
	}
	slog.Warn("schedule ignored an unknown message", "instance_id", ctx.InstanceID())
	return false, nil
}

// applyScheduleControlRequest accepts a control request and either answers
// it at once (nothing changed, or the control is rejected) or appends its
// answer to the state that the following Recur stores.
func applyScheduleControlRequest(ctx *WorkflowContext, state *scheduleState, wire requestWireMessage, now time.Time) (bool, error) {
	replyChannel := requestReplyChannel(ctx.InstanceID(), wire.ID)
	accepted, err := acceptRequest(ctx, replyChannel)
	if err != nil {
		return false, err
	}
	if !accepted {
		return false, nil
	}

	var msg scheduleControlMessage
	if err := json.Unmarshal(wire.Data, &msg); err != nil {
		reason := fmt.Sprintf("failed to decode schedule control: %v", err)
		return false, rejectRequest(ctx, replyChannel, wire.ID, reason)
	}
	changed, rejectReason, err := applyScheduleControl(ctx, state, msg, now)
	if err != nil {
		return false, err
	}
	if rejectReason != "" {
		return false, rejectRequest(ctx, replyChannel, wire.ID, rejectReason)
	}
	if !changed {
		return false, respondRequest(ctx, replyChannel, wire.ID, struct{}{})
	}
	state.Replies = append(state.Replies, pendingReply{
		ReplyChannel: replyChannel,
		RequestID:    wire.ID,
		Outcome:      "done",
	})
	return true, nil
}

// applyScheduleControl applies one control to the state. It reports whether
// the state changed; a nonempty rejection is the request's answer instead.
func applyScheduleControl(ctx *WorkflowContext, state *scheduleState, msg scheduleControlMessage, now time.Time) (changed bool, rejection string, err error) {
	switch msg.Type {
	case "pause":
		if state.Definition.Paused && state.Definition.Note == msg.Note {
			return false, "", nil
		}
		state.Definition.Paused = true
		state.Definition.Note = msg.Note
		state.UpdatedAt = now
		if state.BufferedFire != nil {
			state.BufferedFire = nil
			state.Skipped++
			state.Cancelling = nil
		}
		return true, "", nil
	case "resume":
		wasPaused := state.Definition.Paused
		if !wasPaused && state.Definition.Note == msg.Note {
			return false, "", nil
		}
		state.Definition.Paused = false
		state.Definition.Note = msg.Note
		state.UpdatedAt = now
		if wasPaused {
			state.LastFire = now
		}
		return true, "", nil
	case "update":
		if msg.Definition == nil {
			return false, "update has no definition", nil
		}
		if msg.Definition.ID != state.Definition.ID {
			return false, fmt.Sprintf("update definition ID %q does not match schedule ID %q", msg.Definition.ID, state.Definition.ID), nil
		}
		if reflect.DeepEqual(state.Definition, *msg.Definition) {
			return false, "", nil
		}
		state.Definition = *msg.Definition
		state.UpdatedAt = now
		state.LastFire = now
		if !schedulePolicyBuffersFire(state.Definition.Overlap) && state.BufferedFire != nil {
			state.BufferedFire = nil
			state.Skipped++
		}
		if state.Definition.Overlap != OverlapCancelOther {
			state.Cancelling = nil
		}
		return true, "", nil
	case "trigger":
		if err := startScheduleRun(ctx, state, now, true); err != nil {
			return false, "", err
		}
		return true, "", nil
	default:
		return false, fmt.Sprintf("unknown schedule control type %q", msg.Type), nil
	}
}

const (
	scheduleCancelOutcomeCancelled      = "cancelled"
	scheduleCancelOutcomeEnded          = "ended"
	scheduleCancelOutcomeNotCancellable = "not_cancellable"
	scheduleCancelOutcomeRetry          = "retry"

	scheduleCancelInitialBackoff = time.Second
	scheduleCancelMaxBackoff     = 30 * time.Second
)

type scheduleCancelRunInput struct {
	InstanceID string `json:"instance_id"`
}

type scheduleCancelRunResult struct {
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// scheduleCancelRunActivity cancels one scheduled run through the app-level
// cancellation path, which runs its compensations. It is non-transactional:
// the cancellation is a multi-step operation of its own and must not be part
// of the activity's result transaction. Its outcome is data, so the schedule
// controls the backoff; infrastructure errors still abort the activity.
var scheduleCancelRunActivity = DefineActivity(
	"romancy.schedule.cancel_run",
	func(ctx context.Context, input scheduleCancelRunInput) (scheduleCancelRunResult, error) {
		wfCtx := GetWorkflowContext(ctx)
		if wfCtx == nil {
			return scheduleCancelRunResult{}, fmt.Errorf("workflow context not available")
		}
		app := wfCtx.App()
		if app == nil || app.storage == nil {
			return scheduleCancelRunResult{}, fmt.Errorf("cancelling a scheduled run needs the workflow's app")
		}
		if err := ctx.Err(); err != nil {
			return scheduleCancelRunResult{}, err
		}

		instance, err := app.storage.GetInstance(ctx, input.InstanceID)
		if err != nil {
			if ctx.Err() != nil {
				return scheduleCancelRunResult{}, ctx.Err()
			}
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeRetry, Error: err.Error()}, nil
		}
		if instance == nil || storage.IsTerminalStatus(instance.Status) {
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeEnded}, nil
		}

		err = app.cancelWorkflow(ctx, input.InstanceID, "schedule overlap cancel_other")
		if err == nil {
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeCancelled}, nil
		}
		if ctx.Err() != nil {
			return scheduleCancelRunResult{}, ctx.Err()
		}
		if errors.Is(err, ErrWorkflowNotCancellable) {
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeNotCancellable}, nil
		}
		var notFound *WorkflowNotFoundError
		if errors.As(err, &notFound) {
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeEnded}, nil
		}
		// A run can end between the first status read and the cancellation.
		// Its plain completed/failed error is not a sentinel, so read it again.
		if after, readErr := app.storage.GetInstance(ctx, input.InstanceID); readErr == nil &&
			(after == nil || storage.IsTerminalStatus(after.Status)) {
			return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeEnded}, nil
		}
		return scheduleCancelRunResult{Outcome: scheduleCancelOutcomeRetry, Error: err.Error()}, nil
	},
	WithTransactional[scheduleCancelRunInput, scheduleCancelRunResult](false),
)

// applyDueScheduleCancellations attempts the cancellations whose retry time
// has come. The attempt is a recorded activity and every outcome change is
// carried by the state, so a restart continues the same backoff.
func applyDueScheduleCancellations(ctx *WorkflowContext, state *scheduleState, now time.Time) (bool, error) {
	if len(state.Cancelling) == 0 {
		return false, nil
	}
	running := make(map[string]bool, len(state.Running))
	for _, id := range state.Running {
		running[id] = true
	}
	ids := make([]string, 0, len(state.Cancelling))
	for id := range state.Cancelling {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	changed := false
	for _, id := range ids {
		cancellation := state.Cancelling[id]
		if !running[id] {
			delete(state.Cancelling, id)
			changed = true
			continue
		}
		if cancellation.NextRetry.After(now) {
			continue
		}
		result, err := scheduleCancelRunActivity.Execute(ctx, scheduleCancelRunInput{InstanceID: id})
		if err != nil {
			return changed, err
		}
		switch result.Outcome {
		case scheduleCancelOutcomeCancelled, scheduleCancelOutcomeEnded, scheduleCancelOutcomeNotCancellable:
			delete(state.Cancelling, id)
		case scheduleCancelOutcomeRetry:
			delay := cancellation.Backoff
			if delay < scheduleCancelInitialBackoff {
				delay = scheduleCancelInitialBackoff
			}
			cancellation.NextRetry = now.Add(delay)
			cancellation.Backoff = min(2*delay, scheduleCancelMaxBackoff)
			state.Cancelling[id] = cancellation
		default:
			return changed, fmt.Errorf("unknown schedule cancel outcome %q", result.Outcome)
		}
		changed = true
	}
	return changed, nil
}

func scheduleReceiveTimeout(state scheduleState, now time.Time) (time.Duration, bool) {
	var timeout time.Duration
	ok := false
	if !state.Definition.Paused {
		if next, yes, err := firstScheduleFireAfter(state.Definition, now); err == nil && yes {
			timeout = next.Sub(now)
			ok = true
		}
	}
	for _, cancellation := range state.Cancelling {
		wait := cancellation.NextRetry.Sub(now)
		if wait < 0 {
			wait = 0
		}
		if !ok || wait < timeout {
			timeout = wait
			ok = true
		}
	}
	if state.BufferedFire != nil && (!ok || timeout > 30*time.Second) {
		// A lost DOWN must not hold a buffered run for the whole fire interval.
		timeout = 30 * time.Second
		ok = true
	}
	return timeout, ok
}

func scheduleRunInstanceID(scheduleID string, fire time.Time) string {
	return scheduleID + "-" + fire.UTC().Format(time.RFC3339Nano)
}

// startScheduleRun creates the run's instance and the schedule's monitor on
// it as one recorded effect. A duplicate deterministic run ID is a recorded
// outcome and counts as skipped; storage failures abort the run unrecorded.
func startScheduleRun(ctx *WorkflowContext, state *scheduleState, fire time.Time, triggered bool) error {
	run, err := runEffect(ctx, "romancy.schedule.start_run", func(tx *WorkflowContext) (ScheduleRun, error) {
		s := tx.Storage()
		if s == nil {
			return ScheduleRun{}, fmt.Errorf("storage not available")
		}
		app := tx.App()
		if app == nil {
			return ScheduleRun{}, fmt.Errorf("starting a scheduled run needs the workflow's app")
		}
		def := state.Definition
		input := def.Input
		sourceHash := ""
		if def.Framework == FrameworkGo {
			if len(input) == 0 {
				input = json.RawMessage("null")
			}
			sourceHash = app.workflowSourceHash(def.Workflow)
		} else if len(input) == 0 {
			// edda and shikibu pass the input as keyword arguments.
			input = json.RawMessage("{}")
		}
		startedAt := time.Now().UTC()
		instanceID := scheduleRunInstanceID(def.ID, fire)
		instance := &storage.WorkflowInstance{
			InstanceID:   instanceID,
			WorkflowName: def.Workflow,
			Framework:    def.Framework,
			Status:       storage.StatusRunning,
			InputData:    input,
			SourceHash:   sourceHash,
			StartedAt:    startedAt,
			UpdatedAt:    startedAt,
		}
		downChannel := scheduleChannel + ":" + tx.InstanceID()
		if err := createWatchedInstance(tx, app, instance, downChannel); err != nil {
			return ScheduleRun{}, err
		}
		return ScheduleRun{InstanceID: instanceID, FireTime: fire.UTC(), StartedAt: startedAt, Triggered: triggered}, nil
	})
	if err != nil {
		if errors.Is(err, ErrInstanceAlreadyExists) {
			state.Skipped++
			return nil
		}
		return err
	}
	state.Running = append(state.Running, run.InstanceID)
	state.Recent = append(state.Recent, run)
	if len(state.Recent) > 10 {
		state.Recent = append([]ScheduleRun(nil), state.Recent[len(state.Recent)-10:]...)
	}
	return nil
}
