package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"github.com/i2y/romancy/hooks"
	"github.com/i2y/romancy/internal/migrations"
	"github.com/i2y/romancy/internal/notify"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/outbox"
)

// App is the main entry point for Romancy.
// It manages workflow execution, storage, and background tasks.
type App struct {
	config  *appConfig
	storage storage.Storage
	hooks   hooks.WorkflowHooks
	engine  *replay.Engine

	// Outbox relayer (if enabled)
	outboxRelayer *outbox.Relayer

	// PostgreSQL LISTEN/NOTIFY listener (if enabled)
	notifyListener *notify.Listener

	// Registered workflows
	workflows   map[string]any
	workflowsMu sync.RWMutex

	// Workflow runners (workflow name → runner function)
	workflowRunners   map[string]replay.WorkflowRunner
	workflowRunnersMu sync.RWMutex

	// workflowHashes are the source hashes registered with the workflows (by
	// name): a resumable instance whose SourceHash differs from the registered
	// one is left for a worker that has its version of the code.
	workflowHashes map[string]string

	// Event handlers (workflow name → event type)
	eventHandlers   map[string]string
	eventHandlersMu sync.RWMutex

	// Background task management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Incoming events being stored or waking the workflows that wait for
	// them. Their context is not the run context: at shutdown the runs and
	// loops stop first, while accepted event work has until the deadline.
	eventCtx    context.Context
	eventCancel context.CancelFunc
	eventWG     sync.WaitGroup

	// Shutdown begins by closing stopRequested and setting stopping. During
	// the optional drain the run context is not cancelled yet; activeRuns
	// counts the runs that entered the replay engine and have not detached.
	stopRequested chan struct{}
	stopping      atomic.Bool
	activeRuns    sync.WaitGroup

	// Request calls of this process waiting for their answers, by request ID.
	// A final answer committed in this process closes their shared channel.
	requestWaiters   map[string]*requestWaiter
	requestWaitersMu sync.Mutex

	// Linked children whose cancel is being tried again because a run held
	// their lock (retryLinkedCancel), so that one retry runs per child.
	linkedCancelRetries   map[string]bool
	linkedCancelRetriesMu sync.Mutex

	// Concurrency control semaphores
	resumptionSem *semaphore.Weighted
	timerSem      *semaphore.Weighted
	messageSem    *semaphore.Weighted

	// NOTIFY wake event channels for adaptive backoff
	resumeWakeEvent chan struct{}
	outboxWakeEvent chan struct{}

	// Deadline wake channels for the leader's timer and receive-timeout loops.
	timerDeadlineWake  chan struct{}
	channelTimeoutWake chan struct{}
	// timerCheckObserver is set only by tests that count timer checks.
	timerCheckObserver func()

	// wrapStorage, when set before Start (tests only), wraps the storage
	// Start opens, before any background task can use it.
	wrapStorage func(storage.Storage) storage.Storage

	// Leader election state
	leaderLockID       string
	isLeader           atomic.Bool
	leaderCtx          context.Context
	leaderCancel       context.CancelFunc
	leaderTasksRunning bool
	leaderMu           sync.Mutex

	// State
	initialized bool
	running     bool
	mu          sync.Mutex
}

// NewApp creates a new Romancy application.
func NewApp(opts ...Option) *App {
	config := defaultConfig()
	for _, opt := range opts {
		opt(config)
	}

	// Generate worker ID if not set
	if config.workerID == "" && !config.exclusiveWorker {
		config.workerID = uuid.New().String()
	}
	if config.capabilityKey == nil {
		if key := os.Getenv(capabilityKeyEnv); key != "" {
			config.capabilityKey = []byte(key)
		}
	}

	app := &App{
		config:              config,
		leaderLockID:        storage.NewLockIdentity(config.workerID),
		hooks:               config.hooks,
		workflows:           make(map[string]any),
		workflowRunners:     make(map[string]replay.WorkflowRunner),
		workflowHashes:      make(map[string]string),
		eventHandlers:       make(map[string]string),
		requestWaiters:      make(map[string]*requestWaiter),
		linkedCancelRetries: make(map[string]bool),
		resumptionSem:       semaphore.NewWeighted(int64(config.maxConcurrentResumptions)),
		timerSem:            semaphore.NewWeighted(int64(config.maxConcurrentTimers)),
		messageSem:          semaphore.NewWeighted(int64(config.maxConcurrentMessages)),
		stopRequested:       make(chan struct{}),
		resumeWakeEvent:     make(chan struct{}, 1),
		outboxWakeEvent:     make(chan struct{}, 1),
		timerDeadlineWake:   make(chan struct{}, 1),
		channelTimeoutWake:  make(chan struct{}, 1),
	}
	// Every worker can continue a schedule, so the built-in workflow carries
	// no source hash.
	RegisterWorkflow(app, scheduleWorkflow)
	return app
}

// Start initializes the application and starts background tasks.
func (a *App) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.running {
		return fmt.Errorf("app already running")
	}
	if a.config.exclusiveWorker {
		if a.config.workerID == "" {
			return fmt.Errorf("WithExclusiveWorkerID: the worker ID is empty")
		}
		if strings.Contains(a.config.workerID, "#") {
			return fmt.Errorf("WithExclusiveWorkerID: the worker ID %q contains '#'", a.config.workerID)
		}
	}

	// An App started again after Shutdown admits runs again, and its next
	// Shutdown closes a new channel. Runs still going from the earlier Start
	// keep the channel they were admitted with.
	a.stopping.Store(false)
	a.stopRequested = make(chan struct{})

	// Create the sibling contexts of the runs and the accepted-event work:
	// cancelling the runs at shutdown must not cancel work an event already
	// accepted.
	a.ctx, a.cancel = context.WithCancel(ctx)
	if a.eventCancel != nil {
		a.eventCancel()
	}
	a.eventCtx, a.eventCancel = context.WithCancel(ctx)

	// Initialize storage
	if err := a.initStorage(); err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}

	// With an exclusive worker ID, the locks still held under this ID belong
	// to an earlier process that is gone: release them before any loop
	// starts, instead of waiting for their leases.
	if a.config.exclusiveWorker {
		released, err := a.storage.ReleaseLocksOfWorker(a.ctx, a.config.workerID, leaderLockName)
		if err != nil {
			a.cancel()
			a.eventCancel()
			_ = a.storage.Close()
			a.storage = nil
			return fmt.Errorf("failed to release the locks of exclusive worker %q: %w", a.config.workerID, err)
		}
		if released > 0 {
			slog.Info("released the instance locks of an earlier process with this exclusive worker ID",
				"worker_id", a.config.workerID,
				"instance_locks", released)
		}
	}

	// Start background tasks
	a.startBackgroundTasks()

	a.running = true
	a.initialized = true
	return nil
}

// Shutdown gracefully shuts down the application.
func (a *App) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	if !a.running {
		a.mu.Unlock()
		return nil
	}
	a.running = false
	a.stopping.Store(true)
	if a.stopRequested != nil {
		close(a.stopRequested)
	}
	eventCancel := a.eventCancel
	a.mu.Unlock()

	// One deadline for the whole shutdown: the caller's context or the
	// configured timeout, whichever ends first.
	waitCtx, cancelWait := context.WithTimeout(ctx, a.config.shutdownTimeout)
	defer cancelWait()

	// The optional drain is part of the shutdown deadline. While it lasts the
	// run context is not cancelled: an activity in progress can finish, while
	// the activity and step checks stop a run before its next new work. Runs
	// that detached from their resumption slot are outside this wait.
	if drain := a.config.shutdownDrainTimeout; drain > 0 {
		drainCtx, cancelDrain := context.WithTimeout(waitCtx, drain)
		drained := make(chan struct{})
		go func() {
			a.activeRuns.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-drainCtx.Done():
		}
		cancelDrain()
	}

	// From here on incoming events are refused with 503. Cancel the runs and
	// the background loops first: a cancelled run hands its instance lock back
	// on a detached context, so the lock does not wait for the lease even when
	// accepted-event work below lasts to the deadline.
	if a.cancel != nil {
		a.cancel()
	}

	// Accepted-event work has its own context and keeps running until it
	// finishes or the deadline passes. Once running is false only work that
	// already holds a place can add to eventWG, so starting Wait here cannot
	// race a first Add.
	eventDone := make(chan struct{})
	go func() {
		a.eventWG.Wait()
		close(eventDone)
	}()
	go func() {
		select {
		case <-eventDone:
		case <-waitCtx.Done():
		}
		if eventCancel != nil {
			eventCancel()
		}
	}()

	// Stop the outbox relayer. Stop has no context, and the shutdown does not
	// wait for it past the deadline; cancelling the app above also cancels the
	// relayer's sends, so this normally returns at once.
	if a.outboxRelayer != nil {
		stopped := make(chan struct{})
		go func() {
			a.outboxRelayer.Stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-waitCtx.Done():
		}
	}

	// Stop LISTEN/NOTIFY listener if enabled
	if a.notifyListener != nil {
		if err := a.notifyListener.Stop(waitCtx); err != nil {
			slog.Debug("error stopping LISTEN/NOTIFY listener", "error", err)
		}
	}

	// Wait for the runs and loops and for accepted-event work together. A run
	// that is slow to hand back its lock and an event wake that is slow to
	// finish share the same deadline; neither waits behind the other.
	runsDone := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(runsDone)
	}()
	// Local copies: the goroutine above still reads eventDone.
	runsLeft, eventsLeft := runsDone, eventDone
	timedOut := false
	for (runsLeft != nil || eventsLeft != nil) && !timedOut {
		select {
		case <-runsLeft:
			runsLeft = nil
		case <-eventsLeft:
			eventsLeft = nil
		case <-waitCtx.Done():
			timedOut = true
		}
	}

	// Release the leader lock. Without this, a fresh process starting
	// after a graceful shutdown has to wait the full leader-lease TTL
	// (default 45s) before it can become leader and resume timer /
	// channel / recur checks. The TTL is the safety net for crash
	// scenarios; clean shutdowns should release the lock symmetrically
	// with TryAcquireSystemLock.
	//
	// It is released even when a.isLeader is false: an acquisition that
	// the shutdown's cancel interrupted can have committed and still
	// returned the context's error (the SQLite driver reports a cancel
	// that arrives after the statement ran), leaving the lock ours while
	// the app never knew it led. The release matches only this process's
	// holder. It runs detached from the deadline because an overlapping
	// leader is already tolerated, while a leader lock left behind costs
	// the next process the whole lease.
	if a.storage != nil {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := a.storage.ReleaseSystemLock(releaseCtx, leaderLockName, a.leaderLockID); err != nil {
			slog.Debug("failed to release leader lock on shutdown", "error", err)
		}
		cancel()
		a.isLeader.Store(false)
	}

	// Past the deadline the goroutines that are still running may use storage,
	// so it stays open and the caller gets the timeout error.
	if timedOut {
		if ctx.Err() != nil {
			return fmt.Errorf("shutdown timed out")
		}
		return fmt.Errorf("shutdown timed out after %v", a.config.shutdownTimeout)
	}

	// Close storage
	if a.storage != nil {
		if err := a.storage.Close(); err != nil {
			return fmt.Errorf("failed to close storage: %w", err)
		}
	}

	return nil
}

// beginEventWork reserves a place for the processing of an incoming event,
// unless the app is not running: before Start, or once Shutdown has begun.
// It answers the event work's context, which survives the shutdown cancel of
// the runs and loops until the work finishes or the shutdown deadline passes.
// The caller calls a.eventWG.Done when the processing ends; while it holds
// the place, it may add more of its work to a.eventWG.
func (a *App) beginEventWork() (context.Context, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		return nil, false
	}
	if a.eventCtx == nil {
		// Paths exercised without Start still need a context independent of
		// a.ctx: cancelling the one must not cut the other's accepted work short.
		parent := context.Background()
		if a.ctx != nil {
			parent = context.WithoutCancel(a.ctx)
		}
		a.eventCtx, a.eventCancel = context.WithCancel(parent)
	}
	a.eventWG.Add(1)
	return a.eventCtx, true
}

// initStorage initializes the storage backend.
func (a *App) initStorage() error {
	if a.config.databaseURL == "" {
		a.config.databaseURL = "romancy.db"
	}

	// Determine storage type based on URL
	url := a.config.databaseURL
	isPostgres := len(url) >= 8 && url[:8] == "postgres"

	switch {
	case isPostgres:
		// PostgreSQL
		pgStorage, err := storage.NewPostgresStorage(url)
		if err != nil {
			return fmt.Errorf("failed to create PostgreSQL storage: %w", err)
		}
		a.storage = pgStorage

		// Configure LISTEN/NOTIFY if enabled
		if a.shouldEnableListenNotify(isPostgres) {
			pgStorage.SetNotifyEnabled(true)
			a.initNotifyListener(url)
		}
	case len(url) >= 5 && url[:5] == "mysql":
		// MySQL
		mysqlStorage, err := storage.NewMySQLStorage(url)
		if err != nil {
			return fmt.Errorf("failed to create MySQL storage: %w", err)
		}
		a.storage = mysqlStorage
	default:
		// Default to SQLite
		sqliteStorage, err := storage.NewSQLiteStorage(url)
		if err != nil {
			return fmt.Errorf("failed to create SQLite storage: %w", err)
		}
		a.storage = sqliteStorage
	}

	// Run automatic migrations if enabled
	if a.config.autoMigrate {
		dbType, err := migrations.DetectDBType(url)
		if err != nil {
			slog.Warn("could not detect database type for migrations", "error", err)
		} else {
			// Use custom migrations FS if provided, otherwise use embedded migrations
			migrationsFS := a.config.migrationsFS
			if migrationsFS == nil {
				migrationsFS = EmbeddedMigrationsFS()
			}

			applied, err := migrations.ApplyMigrations(a.ctx, a.storage.DB(), dbType, migrationsFS)
			if err != nil {
				return fmt.Errorf("failed to apply migrations: %w", err)
			}
			if len(applied) > 0 {
				slog.Info("applied database migrations",
					"count", len(applied),
					"versions", applied,
					"db_type", dbType)
			}
		}
	}

	if a.wrapStorage != nil {
		a.storage = a.wrapStorage(a.storage)
	}

	// Create the replay engine
	a.engine = replay.NewEngine(a.storage, a.hooks, a.config.workerID)
	a.engine.SetLockLease(a.config.staleLockTimeout)

	a.engine.SetChannelWaitHook(a.recheckChannelWait)
	a.engine.SetChannelWaitPendingHook(func(context.Context, string) { a.WakeResumption() })

	// Set up compensation runner to execute compensations via the global registry
	a.engine.SetCompensationRunner(func(ctx context.Context, instanceID, funcName string, arg []byte) error {
		executor, ok := GetCompensationExecutor(funcName)
		if !ok {
			return fmt.Errorf("compensation executor not found for %s", funcName)
		}
		compCtx, done := a.compensationContext(ctx, instanceID)
		defer done()
		return executor(compCtx, arg)
	})

	return nil
}

// compensationContext gives a compensation body the context an activity body
// of the instance has: GetWorkflowContext works, and FS and kernel
// primitives run directly (a compensation runs once, like an activity body,
// and its outcome is recorded in history). The activity information names
// the compensated call, while the idempotency key names the compensation row:
// the row is stable when the compensation runs again.
func (a *App) compensationContext(ctx context.Context, instanceID string) (compCtx context.Context, done func()) {
	return a.compensationContextForEntry(ctx, instanceID, nil)
}

// compensationContextForEntry adds the compensation entry's identity to the
// context when the caller knows which row it is executing.
func (a *App) compensationContextForEntry(ctx context.Context, instanceID string, entry *storage.CompensationEntry) (compCtx context.Context, done func()) {
	if entry == nil {
		entry, _ = replay.CompensationEntryFromContext(ctx)
	}
	workflowName := ""
	if a.storage != nil {
		if instance, err := a.storage.GetInstance(ctx, instanceID); err == nil && instance != nil {
			workflowName = instance.WorkflowName
		}
	}
	wfCtx := NewWorkflowContext(ctx, instanceID, a.config.workerID, workflowName, nil, false)
	wfCtx.SetApp(a)
	wfCtx.inActivity = true
	if entry != nil {
		wfCtx.activityInfo = ActivityInfo{
			InstanceID:     instanceID,
			WorkflowName:   workflowName,
			ActivityID:     entry.ActivityID,
			Attempt:        1,
			Compensation:   true,
			IdempotencyKey: compensationIdempotencyKey(instanceID, entry.ID),
		}
		wfCtx.hasActivityInfo = true
	}
	return wfCtx.Context(), wfCtx.cancel
}

// shouldEnableListenNotify determines if LISTEN/NOTIFY should be enabled.
// Returns true if:
//   - useListenNotify is explicitly set to true, or
//   - useListenNotify is nil (auto-detect) and isPostgres is true
func (a *App) shouldEnableListenNotify(isPostgres bool) bool {
	if a.config.useListenNotify != nil {
		return *a.config.useListenNotify
	}
	// Auto-detect: enable for PostgreSQL by default
	return isPostgres
}

// initNotifyListener initializes the PostgreSQL LISTEN/NOTIFY listener.
func (a *App) initNotifyListener(connString string) {
	a.notifyListener = notify.NewListener(
		connString,
		notify.WithReconnectDelay(a.config.notifyReconnectDelay),
	)

	// Register notification handlers
	a.notifyListener.OnNotification(notify.ChannelWorkflowResumable, a.handleWorkflowResumableNotify)
	a.notifyListener.OnNotification(notify.ChannelTimerExpired, a.handleTimerExpiredNotify)
	a.notifyListener.OnNotification(notify.ChannelChannelMessage, a.handleChannelMessageNotify)
	a.notifyListener.OnNotification(notify.ChannelOutboxPending, a.handleOutboxPendingNotify)

	slog.Info("PostgreSQL LISTEN/NOTIFY configured",
		"reconnect_delay", a.config.notifyReconnectDelay)
}

// handleWorkflowResumableNotify handles workflow resumable notifications.
func (a *App) handleWorkflowResumableNotify(ctx context.Context, channel notify.NotifyChannel, payload string) {
	n, err := notify.ParseWorkflowNotification(payload)
	if err != nil {
		slog.Debug("failed to parse workflow notification", "payload", payload, "error", err)
		return
	}

	slog.Debug("received workflow resumable notification", "instance_id", n.InstanceID)

	// Signal wake channel for adaptive backoff reset. The claim loop resumes
	// the instance, so the listener's dispatch neither waits for a resumption
	// slot nor bypasses the claim's workflow and version filters.
	select {
	case a.resumeWakeEvent <- struct{}{}:
	default: // Non-blocking
	}
}

// handleTimerExpiredNotify handles timer expired notifications.
func (a *App) handleTimerExpiredNotify(ctx context.Context, channel notify.NotifyChannel, payload string) {
	// Timer notifications are informational - the timer check loop will pick them up
	// We just log for debugging
	slog.Debug("received timer notification", "payload", payload)
}

// handleChannelMessageNotify handles channel message notifications.
func (a *App) handleChannelMessageNotify(ctx context.Context, channel notify.NotifyChannel, payload string) {
	n, err := notify.ParseChannelMessageNotification(payload)
	if err != nil {
		slog.Debug("failed to parse channel message notification", "payload", payload, "error", err)
		return
	}

	slog.Debug("received channel message notification",
		"channel_name", n.ChannelName, "message_id", n.MessageID, "target", n.TargetInstanceID)

	// Trigger immediate message delivery
	go a.wakeWaitingChannelSubscribersForNotify(ctx, n.ChannelName, n.TargetInstanceID)
}

// handleOutboxPendingNotify handles outbox pending notifications.
func (a *App) handleOutboxPendingNotify(ctx context.Context, channel notify.NotifyChannel, payload string) {
	slog.Debug("received outbox notification", "payload", payload)

	// Signal wake channel for adaptive backoff reset
	select {
	case a.outboxWakeEvent <- struct{}{}:
	default: // Non-blocking
	}
}

// wakeWaitingChannelSubscribersForNotify triggers message delivery for waiting subscribers.
func (a *App) wakeWaitingChannelSubscribersForNotify(ctx context.Context, channelName, targetInstanceID string) {
	if a.storage == nil {
		return
	}

	// If targeted message, only wake the target subscriber
	if targetInstanceID != "" {
		a.deliverToWaitingSubscriber(ctx, targetInstanceID, channelName)
		return
	}

	// Get waiting subscribers for this channel
	subs, err := a.storage.GetChannelSubscribersWaiting(ctx, channelName)
	if err != nil {
		slog.Debug("error getting waiting subscribers", "channel", channelName, "error", err)
		return
	}

	for _, sub := range subs {
		if ctx.Err() != nil {
			break
		}
		a.deliverToWaitingSubscriber(ctx, sub.InstanceID, channelName)
	}
}

// deliverToWaitingSubscriber attempts to deliver messages to a single waiting subscriber.
func (a *App) deliverToWaitingSubscriber(ctx context.Context, instanceID, channelName string) {
	if err := a.messageSem.Acquire(ctx, 1); err != nil {
		return
	}
	go func() {
		defer a.messageSem.Release(1)

		// A check without the lock, to skip the delivery when nothing is
		// pending; under the lock the delivery picks the message itself.
		messages, err := a.storage.GetPendingChannelMessagesForInstance(ctx, instanceID, channelName)
		if err != nil || len(messages) == 0 {
			return
		}

		result, err := a.storage.DeliverChannelMessageWithLock(
			ctx, instanceID, channelName, messages[0],
			storage.NewLockIdentity(a.config.workerID), a.instanceLockLeaseSeconds())
		if err != nil {
			slog.Debug("failed to deliver message from notify", "instance_id", instanceID, "error", err)
			return
		}
		if result != nil {
			slog.Debug("delivered message from notify",
				"instance_id", instanceID, "channel", result.Channel, "message_id", result.MessageID)
		}
	}()
}

// addJitter adds random jitter (±25%) to a duration to prevent thundering herd.
// This helps distribute load when multiple workers start simultaneously.
func addJitter(d time.Duration) time.Duration {
	const jitterPercent = 0.25
	// Generate a factor between (1 - jitterPercent) and (1 + jitterPercent)
	factor := 1.0 + jitterPercent*(2*rand.Float64()-1)
	return time.Duration(float64(d) * factor)
}

// workflowResumptionBackoff is the wait of the resumption loop after
// consecutiveEmpty empty claims. The first empty claim waits twice the base
// (count zero is the base, as this loop has always counted), and each further
// empty claim doubles it up to ceiling. A ceiling that is not positive is
// the historical one, min(32 times the base, 60 seconds). The doubling never
// forms a duration past the ceiling, so even the largest count cannot
// overflow it.
func workflowResumptionBackoff(base, ceiling time.Duration, consecutiveEmpty int) time.Duration {
	if base <= 0 {
		return base
	}
	if consecutiveEmpty <= 0 {
		return base
	}
	if ceiling <= 0 {
		ceiling = defaultWorkflowResumptionCeiling(base)
	} else if ceiling < base {
		ceiling = base
	}

	wait := base
	for doubled := 0; doubled < consecutiveEmpty; doubled++ {
		if wait >= ceiling || wait > ceiling/2 {
			return ceiling
		}
		wait *= 2
	}
	return wait
}

// defaultWorkflowResumptionCeiling is the historical ceiling of the idle
// resumption wait, without forming 32 times a large base.
func defaultWorkflowResumptionCeiling(base time.Duration) time.Duration {
	const maximum = 60 * time.Second
	if base >= maximum/32 {
		return maximum
	}
	return base * 32
}

// addJitterFraction adds random jitter as a fraction of the duration.
// jitterFraction is the maximum fraction of d to add (e.g., 0.3 for ±30%).
func addJitterFraction(d time.Duration, jitterFraction float64) time.Duration {
	jitter := time.Duration(rand.Float64() * float64(d) * jitterFraction)
	return d + jitter
}

// startBackgroundTasks starts all background goroutines.
func (a *App) startBackgroundTasks() {
	// Start PostgreSQL LISTEN/NOTIFY listener if configured
	if a.notifyListener != nil {
		if err := a.notifyListener.Start(a.ctx); err != nil {
			slog.Error("failed to start LISTEN/NOTIFY listener", "error", err)
		}
	}

	// Leader election loop (all workers participate)
	a.wg.Add(1)
	go a.runLeaderElection()

	// Workflow resumption (all workers - uses lock arbitration for distributed coordination)
	a.wg.Add(1)
	go a.runWorkflowResumption()

	// Outbox relayer (all workers - uses SKIP LOCKED for distributed coordination)
	if a.config.outboxEnabled {
		a.outboxRelayer = outbox.NewRelayer(a.storage, outbox.RelayerConfig{
			TargetURL:    a.config.brokerURL,
			PollInterval: a.config.outboxInterval,
			BatchSize:    a.config.outboxBatchSize,
			SendTimeout:  a.config.outboxSendTimeout,
			WakeEvent:    a.outboxWakeEvent,
		})
		a.outboxRelayer.Start(a.ctx)
	}

	// Note: Leader-only tasks (timer check, event timeout, channel timeout,
	// recur check, stale lock cleanup, channel cleanup) are started dynamically
	// when this worker becomes the leader via runLeaderElection().
}

// runLeaderElection periodically tries to become the leader.
// Only the leader runs certain background tasks to reduce DB load.
func (a *App) runLeaderElection() {
	defer a.wg.Done()

	// Try to acquire leadership immediately on startup
	a.tryAcquireLeadership()

	ticker := time.NewTicker(addJitter(a.config.leaderHeartbeatInterval))
	defer ticker.Stop()

	for {
		select {
		case <-a.ctx.Done():
			a.stopLeaderTasks()
			return
		case <-ticker.C:
			a.tryAcquireLeadership()
		}
	}
}

// tryAcquireLeadership attempts to acquire or renew leadership.
func (a *App) tryAcquireLeadership() {
	if a.storage == nil {
		return
	}

	wasLeader := a.isLeader.Load()

	acquired, err := a.storage.TryAcquireSystemLock(
		a.ctx,
		leaderLockName,
		a.leaderLockID,
		int(a.config.leaderLeaseDuration.Seconds()),
	)
	if err != nil {
		a.logLoopError("leader election error", err)
		return
	}

	if acquired && !wasLeader {
		// Became leader - start leader-only tasks
		slog.Info("became leader", "worker_id", a.config.workerID)
		a.isLeader.Store(true)
		a.startLeaderOnlyTasks()
	} else if !acquired && wasLeader {
		// Lost leadership - stop leader-only tasks
		slog.Info("lost leadership", "worker_id", a.config.workerID)
		a.isLeader.Store(false)
		a.stopLeaderTasks()
	}
}

// startLeaderOnlyTasks starts tasks that should only run on the leader.
func (a *App) startLeaderOnlyTasks() {
	a.leaderMu.Lock()
	defer a.leaderMu.Unlock()

	if a.leaderTasksRunning {
		return
	}

	// Create a cancellable context for leader tasks
	a.leaderCtx, a.leaderCancel = context.WithCancel(a.ctx)
	a.leaderTasksRunning = true

	// Timer check
	a.wg.Add(1)
	go a.runTimerCheckWithContext(a.leaderCtx)

	// Event timeout check
	a.wg.Add(1)
	go a.runEventTimeoutCheckWithContext(a.leaderCtx)

	// Channel timeout check
	a.wg.Add(1)
	go a.runChannelTimeoutCheckWithContext(a.leaderCtx)

	// Recurred workflow check
	a.wg.Add(1)
	go a.runRecurCheckWithContext(a.leaderCtx)

	// Stale lock cleanup
	a.wg.Add(1)
	go a.runStaleLockCleanupWithContext(a.leaderCtx)

	// Channel message cleanup
	a.wg.Add(1)
	go a.runChannelCleanupWithContext(a.leaderCtx)

	slog.Debug("started leader-only tasks")
}

// stopLeaderTasks stops all leader-only tasks.
func (a *App) stopLeaderTasks() {
	a.leaderMu.Lock()
	defer a.leaderMu.Unlock()

	if !a.leaderTasksRunning {
		return
	}

	if a.leaderCancel != nil {
		a.leaderCancel()
		a.leaderCancel = nil
	}
	a.leaderTasksRunning = false

	slog.Debug("stopped leader-only tasks")
}

// runStaleLockCleanupWithContext periodically cleans up stale locks with a cancellable context.
func (a *App) runStaleLockCleanupWithContext(ctx context.Context) {
	defer a.wg.Done()

	ticker := time.NewTicker(addJitter(a.config.staleLockInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Leader runs directly (no singleton runner needed when using leader election)
			if err := a.cleanupStaleLocks(); err != nil {
				a.logLoopError("error cleaning up stale locks", err)
			}
		}
	}
}

// cleanupStaleLocks cleans up stale locks and resumes stuck workflows.
func (a *App) cleanupStaleLocks() error {
	if a.storage == nil {
		return nil
	}

	// Heal channel waits stranded by the publish/registration race or by
	// notification loss before looking for expired leases.
	if _, err := a.storage.RequeueChannelWaitsWithPending(a.ctx); err != nil {
		a.logLoopError("error requeuing channel waits", err)
	}

	// Remove expired capability grants.
	if n, err := a.storage.DeleteExpiredCapabilities(a.ctx); err != nil {
		a.logLoopError("error deleting expired capabilities", err)
	} else if n > 0 {
		slog.Debug("deleted expired capabilities", "count", n)
	}

	// Deliver DOWN notifications for terminated actors and free their names.
	if n, err := a.storage.EmitActorDownForTerminated(a.ctx); err != nil {
		a.logLoopError("error emitting actor down notifications", err)
	} else if n > 0 {
		slog.Debug("emitted actor down notifications", "count", n)
	}

	// Cancel the linked children of ended parents: the backstop for a
	// process that stopped between the parent's end and the cancels.
	if links, err := a.storage.ListLinkedTargets(a.ctx, "", 100); err != nil {
		a.logLoopError("error listing linked children", err)
	} else if len(links) > 0 {
		a.cancelLinkedTargets(a.ctx, links)
	}

	// Reclaim tasks whose claim is older than the lock lease (orphaned
	// by a crashed claimant) back to 'open'.
	if n, err := a.storage.ReclaimStaleTasks(a.ctx, a.config.staleLockTimeout); err != nil {
		a.logLoopError("error reclaiming stale tasks", err)
	} else if n > 0 {
		slog.Debug("reclaimed stale tasks", "count", n)
	}

	timeoutSec := a.instanceLockLeaseSeconds()
	staleWorkflows, err := a.storage.CleanupStaleLocks(a.ctx, timeoutSec)
	if err != nil {
		return err
	}

	// Resume stale workflows of the kinds this worker runs; the others are
	// left for the workers that run them.
	names := a.registeredWorkflowNames()
	registered := make(map[string]bool, len(names))
	for _, name := range names {
		registered[name] = true
	}

	var wg sync.WaitGroup
	for _, info := range staleWorkflows {
		if !registered[info.WorkflowName] {
			continue
		}
		if a.ctx.Err() != nil {
			break
		}

		if err := a.resumptionSem.Acquire(a.ctx, 1); err != nil {
			break
		}

		wg.Add(1)
		ctx, slot := a.newRunSlot(func() { a.resumptionSem.Release(1); wg.Done() })
		go func(info storage.StaleWorkflowInfo) {
			defer slot.end()

			if err := a.resumeWorkflow(ctx, info.InstanceID); err != nil {
				a.logLoopError("error resuming workflow", err, "instance_id", info.InstanceID)
			}
		}(info)
	}

	wg.Wait()
	return nil
}

// runTimerCheckWithContext checks for expired timers when the earliest
// pending timer is due, falling back to its configured interval as the
// backstop for deadlines this process did not see registered.
func (a *App) runTimerCheckWithContext(ctx context.Context) {
	defer a.wg.Done()
	a.runDeadlineLoop(ctx, a.timerDeadlineWake, a.config.timerCheckInterval,
		a.storage.NextTimerExpiry, a.checkExpiredTimers,
		"error checking expired timers", "error reading next timer expiry", a.timerCheckObserver)
}

// runDeadlineLoop runs check when the earliest deadline returned by
// nextDeadline is due and at least every interval. kick asks it to read the
// earliest deadline again because this process registered a newer one. The
// first check runs at once: deadlines that passed while no leader ran (a
// restart, a failover) fire without waiting for the interval.
func (a *App) runDeadlineLoop(
	ctx context.Context,
	kick <-chan struct{},
	interval time.Duration,
	nextDeadline func(context.Context) (time.Time, bool, error),
	check func() error,
	checkErrorMessage string,
	deadlineErrorMessage string,
	observer func(),
) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			resetDeadlineTimer(timer, a.planDeadlineWake(interval, nextDeadline, deadlineErrorMessage))
		case <-timer.C:
			if observer != nil {
				observer()
			}
			if err := check(); err != nil {
				a.logLoopError(checkErrorMessage, err)
			}
			resetDeadlineTimer(timer, a.planDeadlineWake(interval, nextDeadline, deadlineErrorMessage))
		}
	}
}

// resetDeadlineTimer replaces timer's wake, draining a concurrent expiry so
// it cannot be mistaken for the new one.
func resetDeadlineTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

// planDeadlineWake answers how long the loop waits before its next check.
// An overdue deadline that the last check could not process is retried only
// often enough to cross the databases' one-second clock resolution; after
// two seconds it is left to the backstop interval rather than spinning.
func (a *App) planDeadlineWake(
	interval time.Duration,
	nextDeadline func(context.Context) (time.Time, bool, error),
	deadlineErrorMessage string,
) time.Duration {
	at, ok, err := nextDeadline(a.ctx)
	if err != nil {
		a.logLoopError(deadlineErrorMessage, err)
		return interval
	}
	if !ok {
		return addJitter(interval)
	}
	now := time.Now()
	if at.After(now) {
		if until := at.Sub(now); until < interval {
			return until
		}
		return interval
	}
	if now.Sub(at) < 2*time.Second {
		return 200 * time.Millisecond
	}
	return interval
}

// checkExpiredTimers processes expired timers.
func (a *App) checkExpiredTimers() error {
	if a.storage == nil {
		return nil
	}

	timers, err := a.storage.FindExpiredTimers(a.ctx, a.config.maxTimersPerBatch)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	for _, timer := range timers {
		if a.ctx.Err() != nil {
			break
		}

		if err := a.timerSem.Acquire(a.ctx, 1); err != nil {
			break
		}

		wg.Add(1)
		ctx, slot := a.newRunSlot(func() { a.timerSem.Release(1); wg.Done() })
		go func(timer *storage.TimerSubscription) {
			defer slot.end()

			if err := a.handleExpiredTimer(ctx, timer); err != nil {
				a.logLoopError("error handling timer", err, "timer_id", timer.TimerID)
			}
		}(timer)
	}

	wg.Wait()
	return nil
}

// handleExpiredTimer handles a single expired timer.
// The run it resumes gets ctx (a.ctx with the loop's run slot).
func (a *App) handleExpiredTimer(ctx context.Context, timer *storage.TimerSubscription) error {
	// Get instance to find workflow name
	instance, err := a.storage.GetInstance(a.ctx, timer.InstanceID)
	if err != nil {
		return err
	}
	if instance == nil {
		// Instance not found, skip (already deleted or invalid)
		return nil
	}

	// A timer that outlived its instance (cancelled or finished while it
	// slept) is dropped: firing it would resume a terminated instance.
	if storage.IsTerminalStatus(instance.Status) {
		_, err := a.storage.RemoveTimerSubscriptionByID(a.ctx, timer.ID)
		return err
	}

	// Try to acquire lock
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(
		a.ctx,
		a.storage,
		timer.InstanceID,
		lockID,
		a.instanceLockLeaseSeconds(),
	)
	if err != nil {
		return err
	}
	if !acquired {
		// Another worker is handling this
		return nil
	}

	// Consume the timer atomically: remove it, record its completion so the
	// replay skips it, and mark the instance runnable. If the resume below
	// does not run it here, the resumption loop picks it up instead of the
	// instance waiting for a timer that no longer exists.
	if err := a.fireTimer(timer, lockID); err != nil {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, timer.InstanceID, lockID)
		if errors.Is(err, errTimerOvertaken) {
			slog.Debug("timer row was already removed", "instance_id", timer.InstanceID, "timer_id", timer.TimerID)
			return nil
		}
		if errors.Is(err, errTimerNotAwaited) {
			return nil
		}
		if errors.Is(err, storage.ErrInstanceTerminated) {
			_, removeErr := a.storage.RemoveTimerSubscriptionByID(a.ctx, timer.ID)
			return removeErr
		}
		return err
	}

	// Call OnTimerFired hook
	a.hooks.OnTimerFired(a.ctx, hooks.TimerFiredInfo{
		InstanceID:   timer.InstanceID,
		WorkflowName: instance.WorkflowName,
		TimerID:      timer.TimerID,
		FiredAt:      time.Now(),
	})

	// The timer fires whether or not this worker runs the workflow: only the
	// leader checks timers, so a timer it left alone would wait for a leader
	// that runs the workflow, and enough of them would fill every batch and
	// keep the other timers from firing. A worker that does not run the
	// instance's workflow, in its version, leaves it running for one that
	// does (ClaimResumableWorkflows claims only what a worker runs).
	if !a.runsInstance(instance) {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, timer.InstanceID, lockID)
		slog.Debug("fired the timer of a workflow this worker does not run",
			"instance_id", timer.InstanceID,
			"workflow_name", instance.WorkflowName,
			"timer_id", timer.TimerID)
		return nil
	}

	// Resume under this epoch: the engine re-acquires the lock as the same
	// holder, so no other run can slip in between.
	return a.resumeWorkflowWithLockID(ctx, timer.InstanceID, lockID)
}

// runsInstance reports whether this worker runs instance: its workflow is
// registered here, in a version that matches the instance's.
func (a *App) runsInstance(instance *storage.WorkflowInstance) bool {
	a.workflowRunnersMu.RLock()
	_, registered := a.workflowRunners[instance.WorkflowName]
	wantHash := a.workflowHashes[instance.WorkflowName]
	a.workflowRunnersMu.RUnlock()
	return registered && sourceHashMatches(wantHash, instance.SourceHash)
}

// errTimerOvertaken reports that the timer row a scan read was already removed.
var errTimerOvertaken = errors.New("timer row already removed")

// errTimerNotAwaited reports a timer fireTimer removed without firing it,
// because its instance was not waiting for a timer.
var errTimerNotAwaited = errors.New("timer not awaited")

// fireTimer removes the timer, records its completion and flips the instance
// to running, in one transaction under the caller's lock.
func (a *App) fireTimer(timer *storage.TimerSubscription, lockID string) (err error) {
	txCtx, err := a.storage.BeginTransaction(a.ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if err != nil && !committed {
			_ = a.storage.RollbackTransaction(txCtx)
		}
	}()
	removed, err := a.storage.RemoveTimerSubscriptionByID(txCtx, timer.ID)
	if err != nil {
		return err
	}
	if !removed {
		return errTimerOvertaken
	}
	// Only an instance waiting for a timer is woken by one. A timer left
	// behind by an earlier run is just removed: firing it would record a
	// completion into, and wake, an instance that waits for something else.
	instance, err := a.storage.GetInstance(txCtx, timer.InstanceID)
	if err != nil {
		return err
	}
	if instance == nil || instance.Status != storage.StatusWaitingForTimer {
		if err := a.storage.CommitTransaction(txCtx); err != nil {
			return err
		}
		committed = true
		return errTimerNotAwaited
	}
	timerResult := map[string]any{
		"timer_id":   timer.TimerID,
		"expires_at": timer.ExpiresAt.Format(time.RFC3339),
		"completed":  true,
	}
	if err := a.engine.RecordActivityResult(txCtx, timer.InstanceID, lockID, timer.TimerID, timerResult, nil); err != nil {
		return fmt.Errorf("failed to record timer result: %w", err)
	}
	if err := a.storage.UpdateInstanceStatusIfLocked(txCtx, timer.InstanceID, storage.StatusRunning, "", lockID); err != nil {
		return err
	}
	return a.storage.CommitTransaction(txCtx)
}

// runEventTimeoutCheckWithContext periodically checks for event timeouts with a cancellable context.
func (a *App) runEventTimeoutCheckWithContext(ctx context.Context) {
	defer a.wg.Done()

	ticker := time.NewTicker(addJitter(a.config.eventTimeoutInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.checkEventTimeouts(); err != nil {
				a.logLoopError("error checking event timeouts", err)
			}
		}
	}
}

// checkEventTimeouts is deprecated - event timeouts are now handled through
// the channel subscription system via checkChannelTimeouts.
// This function now delegates to checkChannelTimeouts for backward compatibility.
func (a *App) checkEventTimeouts() error {
	// Events are now delivered via the channel system.
	// Timeouts are handled by checkChannelTimeouts.
	return a.checkChannelTimeouts()
}

// registerWorkflowWithRunner registers a workflow with its runner function.
// The runner bridges the generic workflow to the replay engine.
func (a *App) registerWorkflowWithRunner(name string, workflow any, runner replay.WorkflowRunner, opts *workflowOptions) {
	a.workflowsMu.Lock()
	a.workflows[name] = workflow
	a.workflowsMu.Unlock()

	a.workflowRunnersMu.Lock()
	a.workflowRunners[name] = runner
	if opts != nil {
		a.workflowHashes[name] = opts.sourceHash
	}
	a.workflowRunnersMu.Unlock()

	if opts != nil && opts.eventHandler {
		a.eventHandlersMu.Lock()
		a.eventHandlers[name] = name // Event type matches workflow name by default
		a.eventHandlersMu.Unlock()
	}
}

// buildInstance builds the row of a new workflow instance: input serialized,
// the source hash of the workflow's registered code, and the parent taken
// from a calling workflow's context. It does not store the instance, so a
// caller inside a transaction (StartChild) can create it as part of its own
// work.
func (a *App) buildInstance(ctx context.Context, workflowName string, input any, opts *startOptions) (*storage.WorkflowInstance, error) {
	// Generate instance ID if not provided
	instanceID := opts.instanceID
	if instanceID == "" {
		instanceID = uuid.New().String()
	}

	// Serialize input
	inputData, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize input: %w", err)
	}

	now := time.Now()
	sourceHash := opts.sourceHash
	if sourceHash == "" {
		sourceHash = a.workflowSourceHash(workflowName)
	}
	parentInstanceID := ""
	if wfCtx := GetWorkflowContext(ctx); wfCtx != nil {
		parentInstanceID = wfCtx.InstanceID()
	}
	if opts.sandboxed && parentInstanceID != "" && a.storage != nil {
		parent, err := a.storage.GetInstance(ctx, parentInstanceID)
		if err != nil {
			return nil, fmt.Errorf("failed to check parent sandbox state: %w", err)
		}
		if parent != nil && parent.Sandboxed {
			return nil, fmt.Errorf("cannot use sandboxed spawn option from sandboxed parent: %w", ErrSandboxed)
		}
	}

	return &storage.WorkflowInstance{
		InstanceID:       instanceID,
		WorkflowName:     workflowName,
		Status:           storage.StatusRunning,
		InputData:        inputData,
		SourceHash:       sourceHash,
		Sandboxed:        opts.sandboxed,
		ParentInstanceID: parentInstanceID,
		StartedAt:        now,
		UpdatedAt:        now,
	}, nil
}

// startWorkflow starts a new workflow instance.
func (a *App) startWorkflow(ctx context.Context, workflowName string, input any, opts *startOptions) (string, error) {
	instance, err := a.buildInstance(ctx, workflowName, input, opts)
	if err != nil {
		return "", err
	}
	instanceID := instance.InstanceID

	lockID := ""
	if a.storage != nil {
		var err error
		if lockID, err = a.createInstance(ctx, instance); err != nil {
			return "", fmt.Errorf("failed to create instance: %w", err)
		}
	}

	if a.isStopping() {
		a.releaseRunLock(ctx, instanceID, lockID)
		return instanceID, nil
	}

	// Start workflow execution asynchronously. The run calls the
	// OnWorkflowStart hook, as every later run of the instance does.
	runCtx, tracked := a.beginRun()
	if !tracked && a.isStopping() {
		a.releaseRunLock(ctx, instanceID, lockID)
		return instanceID, nil
	}
	go func() {
		if tracked {
			defer a.wg.Done()
		}
		if err := a.runWorkflow(runCtx, instanceID, workflowName, input, lockID); err != nil {
			slog.Error("workflow failed", "instance_id", instanceID, "error", err)
		}
	}()

	return instanceID, nil
}

// beginRun answers the context of a first run that starts now. While the app
// runs, the run is one of its background tasks: Shutdown cancels it and waits
// for it before it closes storage, and the instance stays running for a later
// run, as a resumed run does. The caller calls a.wg.Done when the run ends if
// tracked is true. Before Start the run is not tracked; once Shutdown has
// begun the caller does not start it here.
func (a *App) beginRun() (ctx context.Context, tracked bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		return context.Background(), false
	}
	a.wg.Add(1)
	return a.ctx, true
}

func (a *App) isStopping() bool {
	return a.stopping.Load()
}

// engineRunKey carries the run's drain count through the context the engine
// and the WorkflowContext derive from, so WorkflowContext.Detach can end it
// while the run itself goes on.
type engineRunKey struct{}

type engineRun struct {
	app *App
	// stop is the stopRequested of the Start the run was admitted under.
	stop <-chan struct{}
	once sync.Once
}

func (r *engineRun) end() {
	r.once.Do(func() { r.app.activeRuns.Done() })
}

// beginEngineRun admits a run into the engine and counts it for the drain.
// The admission and Shutdown's stopping mark share a.mu: a run that passes
// here is already counted when the drain begins to wait, and no later run
// can be added after it. Returns false once Shutdown has begun.
func (a *App) beginEngineRun(ctx context.Context) (context.Context, *engineRun, bool) {
	a.mu.Lock()
	if a.isStopping() {
		a.mu.Unlock()
		return ctx, nil, false
	}
	a.activeRuns.Add(1)
	stop := a.stopRequested
	a.mu.Unlock()

	run := &engineRun{app: a, stop: stop}
	return context.WithValue(ctx, engineRunKey{}, run), run, true
}

// currentStopRequested returns the stopRequested of the current Start.
func (a *App) currentStopRequested() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopRequested
}

func (a *App) releaseRunLock(ctx context.Context, instanceID, lockID string) {
	if lockID == "" || a.storage == nil {
		return
	}
	_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID)
}

// instanceLockLeaseSeconds returns the lease of every lock this worker takes
// on a workflow instance, in whole seconds.
func (a *App) instanceLockLeaseSeconds() int {
	return int(a.config.staleLockTimeout.Seconds())
}

// createInstance stores a new instance. When this worker runs the workflow
// and ctx is not in a transaction, the instance is stored holding the lock
// of its first run, whose identity it answers: no resumption poll (of this
// worker or another) can claim it before that run. Inside a caller's
// transaction (an activity that starts a workflow) it is stored unlocked, so
// that it commits or rolls back with the caller's work; a poll runs it if
// the first run cannot take it.
func (a *App) createInstance(ctx context.Context, instance *storage.WorkflowInstance) (string, error) {
	a.workflowRunnersMu.RLock()
	_, runsHere := a.workflowRunners[instance.WorkflowName]
	a.workflowRunnersMu.RUnlock()
	if !runsHere || a.storage.InTransaction(ctx) || a.isStopping() {
		return "", a.storage.CreateInstance(ctx, instance)
	}

	lockID := storage.NewLockIdentity(a.config.workerID)
	txCtx, err := a.storage.BeginTransaction(ctx)
	if err != nil {
		return "", err
	}
	if err := a.storage.CreateInstance(txCtx, instance); err != nil {
		_ = a.storage.RollbackTransaction(txCtx)
		return "", err
	}
	acquired, err := a.storage.TryAcquireLock(txCtx, instance.InstanceID, lockID, a.instanceLockLeaseSeconds())
	if err != nil || !acquired {
		_ = a.storage.RollbackTransaction(txCtx)
		if err == nil {
			err = fmt.Errorf("could not lock new instance %s", instance.InstanceID)
		}
		return "", err
	}
	if err := a.storage.CommitTransaction(txCtx); err != nil {
		return "", err
	}
	return lockID, nil
}

// runWorkflow executes the first run of a workflow instance; input is reported
// to the OnWorkflowStart hook. lockID is the lock the instance was created
// with ("" when it was created unlocked).
func (a *App) runWorkflow(ctx context.Context, instanceID, workflowName string, input any, lockID string) error {
	if a.isStopping() {
		a.releaseRunLock(ctx, instanceID, lockID)
		return nil
	}

	// Get the runner for this workflow
	a.workflowRunnersMu.RLock()
	runner, ok := a.workflowRunners[workflowName]
	a.workflowRunnersMu.RUnlock()

	if !ok {
		return fmt.Errorf("workflow %s not registered", workflowName)
	}

	runCtx, run, admitted := a.beginEngineRun(ctx)
	if !admitted {
		a.releaseRunLock(ctx, instanceID, lockID)
		return nil
	}
	defer run.end()

	err := a.engine.StartWorkflowWithLockID(runCtx, instanceID, workflowName, input, runner, lockID)
	a.afterRun(runCtx, instanceID)
	return err
}

// registeredWorkflowNames answers the names of the workflows this worker can run.
func (a *App) registeredWorkflowNames() []string {
	a.workflowRunnersMu.RLock()
	defer a.workflowRunnersMu.RUnlock()
	names := make([]string, 0, len(a.workflowRunners))
	for name := range a.workflowRunners {
		names = append(names, name)
	}
	return names
}

// registeredWorkflowVersions lists the workflows this worker runs with the
// source hash of its code for each, so a claim takes only instances this
// worker will run (see sourceHashMatches).
func (a *App) registeredWorkflowVersions() []storage.WorkflowVersion {
	a.workflowRunnersMu.RLock()
	defer a.workflowRunnersMu.RUnlock()
	versions := make([]storage.WorkflowVersion, 0, len(a.workflowRunners))
	for name := range a.workflowRunners {
		versions = append(versions, storage.WorkflowVersion{Name: name, SourceHash: a.workflowHashes[name]})
	}
	return versions
}

// resumeWorkflow resumes a workflow (for stale lock recovery).
func (a *App) resumeWorkflow(ctx context.Context, instanceID string) error {
	return a.resumeWorkflowWithLockID(ctx, instanceID, storage.NewLockIdentity(a.config.workerID))
}

// resumeWorkflowWithLockID resumes under an existing claim epoch. Callers
// that batch-claimed instances pass the identity they claimed with.
func (a *App) resumeWorkflowWithLockID(ctx context.Context, instanceID, lockID string) error {
	// A caller may already hold the lock under lockID (a batch claim, a fired
	// timer); every path that does not reach the engine frees it, so the
	// instance is not left leased to a run that never happens.
	release := func() { a.releaseRunLock(ctx, instanceID, lockID) }
	if a.isStopping() {
		release()
		return nil
	}

	// Get the instance to find the workflow name
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil {
		release()
		return fmt.Errorf("failed to get instance: %w", err)
	}
	if instance == nil {
		return fmt.Errorf("instance %s not found", instanceID)
	}

	// Get the runner for this workflow
	a.workflowRunnersMu.RLock()
	runner, ok := a.workflowRunners[instance.WorkflowName]
	wantHash := a.workflowHashes[instance.WorkflowName]
	a.workflowRunnersMu.RUnlock()

	if !ok {
		release()
		return fmt.Errorf("workflow %s not registered", instance.WorkflowName)
	}

	// An instance written by another version of the code replays differently:
	// it is left for a worker that has its version (when both sides carry a
	// hash; a missing hash matches, as before).
	if !sourceHashMatches(wantHash, instance.SourceHash) {
		release()
		return fmt.Errorf("%w: instance %s has %q, this worker has %q", ErrSourceHashMismatch, instanceID, instance.SourceHash, wantHash)
	}

	runCtx, run, admitted := a.beginEngineRun(ctx)
	if !admitted {
		release()
		return nil
	}
	defer run.end()

	err = a.engine.ResumeWorkflowWithLockID(runCtx, instanceID, lockID, runner)
	a.afterRun(runCtx, instanceID)
	return err
}

// holdBackRetry keeps an instance that a run left ready to claim after an
// error (an aborted run, say) from every worker's claims for the poll
// interval: it locks the instance again, under a new identity, and releases
// it when the interval ends, or at once on shutdown. The same error may well
// end the next run, and without the pause every free resumption slot would
// replay the instance at once; with it, the instance runs about once per
// interval. It reports whether it holds the instance. A failed or cancelled
// instance, or one another worker has taken since, is left alone.
func (a *App) holdBackRetry(ctx context.Context, instanceID string) bool {
	if a.isStopping() || ctx.Err() != nil {
		return false
	}
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err == nil && (instance == nil || instance.Status != storage.StatusRunning || instance.LockedBy != "") {
		return false
	}
	// A new identity: writes still in flight from the run, under the run's
	// identity, stay fenced off.
	holdID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(ctx, a.storage, instanceID, holdID, a.instanceLockLeaseSeconds())
	if err != nil || !acquired {
		return false
	}
	// The caller is a run counted in a.wg, so the counter is above zero and
	// this Add may race with Shutdown's Wait.
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		select {
		case <-time.After(a.config.workflowResumptionInterval):
		case <-ctx.Done():
			_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, holdID)
			return
		}
		_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, holdID)
		a.WakeResumption()
	}()
	return true
}

// sourceHashMatches reports whether an instance written with code version
// have may run on a worker registered with version want; a missing hash on
// either side matches.
func sourceHashMatches(want, have string) bool {
	return want == "" || have == "" || want == have
}

// GetInstance retrieves a workflow instance by ID.
func (a *App) GetInstance(ctx context.Context, instanceID string) (*storage.WorkflowInstance, error) {
	if a.storage == nil {
		return nil, fmt.Errorf("storage not initialized")
	}

	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if instance == nil {
		return nil, &WorkflowNotFoundError{InstanceID: instanceID}
	}

	return instance, nil
}

// FindInstances searches for workflow instances with input filters.
// This is a convenience method for searching workflows by their input data.
//
// The inputFilters parameter maps JSON paths to expected values:
//   - "customer.id" -> "12345" matches input like {"customer": {"id": "12345"}}
//   - "status" -> "active" matches input like {"status": "active"}
//
// Values are compared with exact match. Supported value types:
//   - string: Exact string match
//   - int/float64: Numeric comparison
//   - bool: Boolean comparison
//   - nil: Matches null values
//
// Example:
//
//	instances, err := app.FindInstances(ctx, map[string]any{
//	    "order.customer_id": "cust_123",
//	    "order.status": "pending",
//	})
func (a *App) FindInstances(ctx context.Context, inputFilters map[string]any) ([]*storage.WorkflowInstance, error) {
	return a.FindInstancesWithOptions(ctx, storage.ListInstancesOptions{
		InputFilters: inputFilters,
	})
}

// FindInstancesWithOptions searches for workflow instances with full options.
// Use this when you need pagination, status filters, or other advanced options
// in addition to input filters.
func (a *App) FindInstancesWithOptions(ctx context.Context, opts storage.ListInstancesOptions) ([]*storage.WorkflowInstance, error) {
	if a.storage == nil {
		return nil, fmt.Errorf("storage not initialized")
	}

	result, err := a.storage.ListInstances(ctx, opts)
	if err != nil {
		return nil, err
	}

	return result.Instances, nil
}

// errWorkflowLockedByAnotherWorker reports that an instance's lock is held
// by another run. It is a sentinel (with the message this condition has
// always had) so callers that may retry, such as DeleteSchedule, recognize
// this transient failure with errors.Is.
var errWorkflowLockedByAnotherWorker = errors.New("workflow is locked by another worker")

// cancelWorkflow cancels a running workflow and executes compensations.
func (a *App) cancelWorkflow(ctx context.Context, instanceID, reason string) error {
	if a.storage == nil {
		return fmt.Errorf("storage not initialized")
	}

	// Get the instance to check its status
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	if instance == nil {
		return &WorkflowNotFoundError{InstanceID: instanceID}
	}

	// Check if the workflow can be cancelled
	switch instance.Status {
	case storage.StatusCompleted:
		return fmt.Errorf("cannot cancel completed workflow")
	case storage.StatusFailed:
		return fmt.Errorf("cannot cancel failed workflow")
	case storage.StatusCancelled:
		return nil // Already cancelled, idempotent
	case storage.StatusCompensating:
		// Already winding down: a cancel would stop its compensations
		// half-way (SEMANTICS §1).
		return ErrWorkflowNotCancellable
	}

	// Try to acquire lock
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(
		ctx,
		a.storage,
		instanceID,
		lockID,
		a.instanceLockLeaseSeconds(),
	)
	if err != nil {
		return fmt.Errorf("failed to acquire lock: %w", err)
	}
	if !acquired {
		return errWorkflowLockedByAnotherWorker
	}
	defer func() { _ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID) }()

	// Note: Event subscription cleanup is handled by CancelInstance

	// Execute compensations in reverse order (LIFO)
	if err := a.executeCompensations(ctx, instanceID, lockID); err != nil {
		// Log compensation errors but continue with cancellation
		slog.Error("error executing compensations", "instance_id", instanceID, "error", err)
	}

	// Mark the workflow as cancelled
	if err := a.storage.CancelInstance(ctx, instanceID, reason); err != nil {
		// Translate internal storage error to public API error
		if errors.Is(err, storage.ErrWorkflowNotCancellable) {
			return ErrWorkflowNotCancellable
		}
		return fmt.Errorf("failed to cancel instance: %w", err)
	}

	// Call hook
	a.hooks.OnWorkflowCancelled(ctx, hooks.WorkflowCancelledInfo{
		InstanceID:   instanceID,
		WorkflowName: instance.WorkflowName,
		Reason:       reason,
		Duration:     time.Since(instance.StartedAt),
	})

	a.afterRun(ctx, instanceID)
	return nil
}

// executeCompensations executes all pending compensations for a workflow in LIFO order.
// Status is tracked via history events (CompensationExecuted, CompensationFailed).
func (a *App) executeCompensations(ctx context.Context, instanceID, lockID string) error {
	// Get pending compensations (ordered by created_at DESC - LIFO)
	compensations, err := a.storage.GetCompensations(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("failed to get compensations: %w", err)
	}

	if len(compensations) == 0 {
		return nil
	}

	// Get executed compensation IDs from history
	executedIDs, err := a.getExecutedCompensationIDs(ctx, instanceID)
	if err != nil {
		return fmt.Errorf("failed to get executed compensations: %w", err)
	}

	var lastErr error
	for _, comp := range compensations {
		// Skip already executed compensations
		if _, executed := executedIDs[comp.ID]; executed {
			continue
		}

		// Get the compensation executor
		executor, ok := GetCompensationExecutor(comp.ActivityName)
		if !ok {
			slog.Warn("compensation executor not found", "activity", comp.ActivityName)
			_ = a.recordCompensationResult(ctx, instanceID, lockID, comp, false, "executor not found")
			continue
		}

		// Execute the compensation
		compCtx, done := a.compensationContextForEntry(ctx, instanceID, comp)
		err := executor(compCtx, comp.Args)
		done()
		if err != nil {
			slog.Error("compensation failed", "activity", comp.ActivityName, "error", err)
			_ = a.recordCompensationResult(ctx, instanceID, lockID, comp, false, err.Error())
			lastErr = err
			continue
		}

		// Record success in history
		if err := a.recordCompensationResult(ctx, instanceID, lockID, comp, true, ""); err != nil {
			slog.Error("failed to record compensation result", "error", err)
		}
	}

	return lastErr
}

// getExecutedCompensationIDs returns a set of compensation IDs that have been executed.
func (a *App) getExecutedCompensationIDs(ctx context.Context, instanceID string) (map[int64]bool, error) {
	executed := make(map[int64]bool)

	// Iterate through all history events to find compensation results
	var afterID int64
	const pageSize = 100
	for {
		events, hasMore, err := a.storage.GetHistoryPaginated(ctx, instanceID, afterID, pageSize)
		if err != nil {
			return nil, err
		}
		for _, event := range events {
			if event.EventType == storage.HistoryCompensationExecuted ||
				event.EventType == storage.HistoryCompensationFailed {
				// Parse compensation_id from event data
				var eventData map[string]any
				if err := json.Unmarshal(event.EventData, &eventData); err == nil {
					if id, ok := eventData["compensation_id"].(float64); ok {
						executed[int64(id)] = true
					}
				}
			}
			afterID = event.ID
		}
		if !hasMore {
			break
		}
	}
	return executed, nil
}

// recordCompensationResult records a compensation execution result to history.
func (a *App) recordCompensationResult(ctx context.Context, instanceID, lockID string, entry *storage.CompensationEntry, success bool, errorMsg string) error {
	eventType := storage.HistoryCompensationExecuted
	if !success {
		eventType = storage.HistoryCompensationFailed
	}

	eventData := map[string]any{
		"compensation_id": entry.ID,
		"activity_id":     entry.ActivityID,
		"activity_name":   entry.ActivityName,
	}
	if errorMsg != "" {
		eventData["error"] = errorMsg
	}

	eventDataBytes, err := json.Marshal(eventData)
	if err != nil {
		return err
	}

	return a.storage.AppendHistoryIfLocked(ctx, &storage.HistoryEvent{
		InstanceID: instanceID,
		ActivityID: fmt.Sprintf("compensation:%d", entry.ID),
		EventType:  eventType,
		EventData:  eventDataBytes,
		DataType:   "json",
	}, lockID)
}

// Handler returns an http.Handler for CloudEvents and health endpoints.
// This allows integration with existing HTTP routers (gin, echo, chi, etc.).
// It routes on the request path ("/", "/health/live", "/cancel/{id}", ...),
// so a handler mounted under a prefix needs http.StripPrefix.
//
// Example with chi:
//
//	r := chi.NewRouter()
//	r.Mount("/romancy", http.StripPrefix("/romancy", app.Handler()))
//	http.ListenAndServe(":8080", r)
//
// Example with standard http.ServeMux:
//
//	mux := http.NewServeMux()
//	mux.Handle("/api/workflows/", http.StripPrefix("/api/workflows", app.Handler()))
//	http.ListenAndServe(":8080", mux)
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleCloudEvent)
	mux.HandleFunc("/health/live", a.handleLivenessProbe)
	mux.HandleFunc("/health/ready", a.handleReadinessProbe)
	mux.HandleFunc("/cancel/", a.handleCancel)
	return mux
}

// ListenAndServe starts the HTTP server for CloudEvents.
// For integration with existing HTTP routers, use Handler() instead.
func (a *App) ListenAndServe(addr string) error {
	return http.ListenAndServe(addr, a.Handler())
}

// CloudEvent represents a CloudEvents v1.0 event.
type CloudEvent struct {
	ID              string          `json:"id"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	SpecVersion     string          `json:"specversion"`
	Time            *time.Time      `json:"time,omitempty"`
	DataSchema      string          `json:"dataschema,omitempty"`
	Subject         string          `json:"subject,omitempty"`
	DataContentType string          `json:"datacontenttype,omitempty"`
	Data            json.RawMessage `json:"data,omitempty"` // bytes as a JSON string in base64
	Extensions      map[string]any  `json:"-"`              // CloudEvents extension attributes

	// binary tells an event whose data is bytes, which binaryData holds
	// (SEMANTICS §3c), from one whose data is JSON.
	binary     bool
	binaryData []byte
}

// UnmarshalJSON implements custom JSON unmarshaling to capture extension attributes.
func (e *CloudEvent) UnmarshalJSON(data []byte) error {
	// First, unmarshal into a map to get all fields
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	// Known standard fields
	standardFields := map[string]bool{
		"id": true, "type": true, "source": true, "specversion": true,
		"time": true, "dataschema": true, "subject": true, "data": true,
		"datacontenttype": true,
	}

	// Unmarshal standard fields
	if v, ok := raw["id"]; ok {
		_ = json.Unmarshal(v, &e.ID)
	}
	if v, ok := raw["type"]; ok {
		_ = json.Unmarshal(v, &e.Type)
	}
	if v, ok := raw["source"]; ok {
		_ = json.Unmarshal(v, &e.Source)
	}
	if v, ok := raw["specversion"]; ok {
		_ = json.Unmarshal(v, &e.SpecVersion)
	}
	if v, ok := raw["time"]; ok {
		_ = json.Unmarshal(v, &e.Time)
	}
	if v, ok := raw["dataschema"]; ok {
		_ = json.Unmarshal(v, &e.DataSchema)
	}
	if v, ok := raw["subject"]; ok {
		_ = json.Unmarshal(v, &e.Subject)
	}
	if v, ok := raw["datacontenttype"]; ok {
		_ = json.Unmarshal(v, &e.DataContentType)
	}
	if v, ok := raw["data"]; ok {
		e.Data = v
	}

	// Collect extension attributes (non-standard fields)
	e.Extensions = make(map[string]any)
	for key, val := range raw {
		if !standardFields[key] {
			var extVal any
			if err := json.Unmarshal(val, &extVal); err == nil {
				e.Extensions[key] = extVal
			}
		}
	}

	return nil
}

// handleCloudEvent handles incoming CloudEvents, in structured or binary
// content mode (readCloudEvent). It answers 400 to a request that holds no
// valid event, 202 once the event is stored, 503 while the app is not running
// and 500 when storing fails; both are retryable, and the sender sends the
// event again.
func (a *App) handleCloudEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	event, err := readCloudEvent(r)
	if err != nil {
		errType := "ParseError"
		var readErr *cloudEventReadError
		if errors.As(err, &readErr) {
			errType = readErr.errType
		}
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":      err.Error(),
			"error_type": errType,
			"retryable":  "false",
		})
		return
	}

	// An event published to a sealed channel must carry a channel_pub token
	// in the capabilitytoken extension (binary mode: the ce-capabilitytoken
	// header), checked before the event is accepted. The token is not kept
	// with the event.
	token, _ := event.Extensions[cloudEventTokenExtension].(string)
	delete(event.Extensions, cloudEventTokenExtension)
	if err := a.acceptCloudEvent(r.Context(), event, token); err != nil {
		status, errType, retryable := http.StatusInternalServerError, "InternalError", "true"
		switch {
		case errors.Is(err, ErrChannelForbidden):
			status, errType, retryable = http.StatusForbidden, "Forbidden", "false"
		case errors.Is(err, errAppNotRunning):
			status, errType = http.StatusServiceUnavailable, "ServiceUnavailable"
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":      err.Error(),
			"error_type": errType,
			"retryable":  retryable,
		})
		return
	}

	// Return 202 Accepted (CloudEvents HTTP Protocol Binding)
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "accepted"})
}

// errAppNotRunning refuses an incoming event while the app is not running:
// before Start, or once Shutdown has begun.
var errAppNotRunning = ErrAppNotRunning

// acceptCloudEvent stores an incoming event before the endpoint answers 202
// (SEMANTICS §3c): it publishes the event to its channel and, unless the event
// is targeted at one instance, creates the instance of the workflow that
// handles its type. The wake of the workflows waiting on the channel runs
// after the answer, and Shutdown waits for it. A wake cut short leaves the
// message pending, and the sweep that requeues waits with pending messages
// resumes the waiters.
func (a *App) acceptCloudEvent(ctx context.Context, event *CloudEvent, token string) error {
	eventCtx, ok := a.beginEventWork()
	if !ok {
		return errAppNotRunning
	}
	defer a.eventWG.Done()

	channelName := cloudEventChannel(event)
	if err := checkChannelSeal(ctx, a.storage, storage.CapabilityKindChannelPub, channelName, token); err != nil {
		return err
	}

	// Call OnEventReceived hook
	a.hooks.OnEventReceived(ctx, hooks.EventReceivedInfo{
		EventType:   event.Type,
		EventID:     event.ID,
		EventSource: event.Source,
		InstanceID:  "", // Not known at this point
	})

	// Workflows waiting via WaitEvent (which receives from a channel) read
	// the event from its channel.
	payload, metadataJSON, err := cloudEventChannelMessage(event)
	if err != nil {
		return err
	}
	message, err := payload.publish(ctx, a.storage, channelName, metadataJSON)
	if err != nil {
		return fmt.Errorf("failed to publish event to channel: %w", err)
	}

	// An event type that a workflow handles starts that workflow, with the
	// event data as input. Its first run continues after the answer. An event
	// targeted at one instance is for that instance only, and starts nothing.
	target := cloudEventTarget(event)
	a.eventHandlersMu.RLock()
	workflowName, hasHandler := a.eventHandlers[event.Type]
	a.eventHandlersMu.RUnlock()
	if hasHandler && target == "" {
		var inputData any
		if event.Data != nil {
			_ = json.Unmarshal(event.Data, &inputData)
		}
		if _, err := a.startWorkflow(ctx, workflowName, inputData, &startOptions{}); err != nil {
			return fmt.Errorf("failed to start workflow %s from event: %w", workflowName, err)
		}
	}

	// Wake up waiting subscribers. DeliverChannelMessageWithLock takes the
	// lock of each one and records the message in its history.
	a.eventWG.Add(1)
	go func() {
		defer a.eventWG.Done()
		a.wakeWaitingChannelSubscribers(eventCtx, message)
		if target != "" {
			a.resumeWaitOnTypeAlone(eventCtx, target, event.Type)
		}
	}()
	return nil
}

// resumeWaitOnTypeAlone returns the target of a targeted event to running
// when it waits on the event type alone: a WaitEvent that began before
// targeted events were stored on the instance's direct channel, which its
// wait does not cover (or a plain Receive of the type). The next WaitEvent
// of the run reads the event there. A WaitEvent that waits on both channels
// got the event from the wake.
func (a *App) resumeWaitOnTypeAlone(ctx context.Context, instanceID, eventType string) {
	waiting := func() (string, bool) {
		sub, err := a.storage.GetChannelSubscription(ctx, instanceID, eventType)
		if err != nil || sub == nil || sub.ActivityID == "" {
			return "", false
		}
		mailbox, err := a.storage.GetChannelSubscription(ctx, instanceID, fmt.Sprintf("%s:%s", eventType, instanceID))
		if err != nil || (mailbox != nil && mailbox.ActivityID != "") {
			return "", false
		}
		return sub.ActivityID, true
	}
	activityID, ok := waiting()
	if !ok {
		return
	}
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(ctx, a.storage, instanceID, lockID, a.instanceLockLeaseSeconds())
	if err != nil || !acquired {
		return // a delivery or a run has the instance; its next WaitEvent reads the event
	}
	released := false
	defer func() {
		if !released {
			_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID)
		}
	}()
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil || instance == nil || instance.Status != storage.StatusWaitingForMessage {
		return
	}
	if current, ok := waiting(); !ok || current != activityID {
		return // the wait ended or changed meanwhile
	}
	txCtx, err := a.storage.BeginTransaction(ctx)
	if err != nil {
		return
	}
	if err := a.storage.ClearChannelWaitingState(txCtx, instanceID, eventType); err != nil {
		_ = a.storage.RollbackTransaction(txCtx)
		return
	}
	if err := a.storage.UpdateInstanceStatusIfLocked(txCtx, instanceID, storage.StatusRunning, "", lockID); err != nil {
		_ = a.storage.RollbackTransaction(txCtx)
		return
	}
	if err := a.storage.CommitTransaction(txCtx); err != nil {
		slog.Debug("could not resume the target of a targeted event", "instance_id", instanceID, "error", err)
		return
	}
	// Released before the wake, so that the resumption loop can claim it.
	released = true
	_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID)
	a.WakeResumption()
}

// leaderLockName is the system lock the leader holds.
const leaderLockName = "romancy_leader"

// cloudEventTokenExtension is the CloudEvents extension attribute that
// carries a channel_pub capability token for a sealed channel.
const cloudEventTokenExtension = "capabilitytoken"

// cloudEventChannel is the channel an incoming event is published to: its
// type, or the target's direct channel "{type}:{instance}" for an event
// targeted at one instance with the romancyinstanceid extension, so that no
// other instance receives it (SEMANTICS §3c).
func cloudEventChannel(event *CloudEvent) string {
	if id := cloudEventTarget(event); id != "" {
		return fmt.Sprintf("%s:%s", event.Type, id)
	}
	return event.Type
}

// cloudEventTarget is the instance an event is targeted at (the
// romancyinstanceid extension), or "" for an event of every waiter.
func cloudEventTarget(event *CloudEvent) string {
	id, _ := event.Extensions["romancyinstanceid"].(string)
	return id
}

// cloudEventChannelMessage is the channel message that stores an event
// (SEMANTICS §3c), in the form that the CloudEvents endpoints of Edda and
// Shikibu store too. The data is the event's data, what a Receive of the
// channel returns: JSON, or bytes in a binary message. The metadata holds
// the event's attributes under ce_ keys, which WaitEvent of every runtime
// reads: ce_specversion, ce_id, ce_source and ce_type, those of ce_time,
// ce_datacontenttype, ce_dataschema and ce_subject that the event has, and
// ce_extensions, its extension attributes (the capability token is not
// among them).
func cloudEventChannelMessage(event *CloudEvent) (payload messagePayload, metadata []byte, err error) {
	switch {
	case event.binary:
		payload = messagePayload{data: event.binaryData, binary: true}
	case len(event.Data) == 0:
		payload = messagePayload{data: []byte("null")}
	default:
		payload = messagePayload{data: event.Data}
	}
	attributes := map[string]any{
		"ce_specversion": event.SpecVersion,
		"ce_id":          event.ID,
		"ce_source":      event.Source,
		"ce_type":        event.Type,
	}
	for key, value := range map[string]string{
		"ce_datacontenttype": event.DataContentType,
		"ce_dataschema":      event.DataSchema,
		"ce_subject":         event.Subject,
	} {
		if value != "" {
			attributes[key] = value
		}
	}
	if event.Time != nil {
		attributes["ce_time"] = event.Time.Format(time.RFC3339Nano)
	}
	if len(event.Extensions) > 0 {
		attributes["ce_extensions"] = event.Extensions
	}
	metadata, err = json.Marshal(attributes)
	if err != nil {
		return messagePayload{}, nil, fmt.Errorf("failed to serialize event attributes: %w", err)
	}
	return payload, metadata, nil
}

// wakeWaitingChannelSubscribers wakes the subscribers waiting on a stored
// message's channel; each delivery records the oldest message its subscriber
// may receive now, which need not be this one.
// This is the App-level version of wakeWaitingSubscribers from channels.go.
// Targeted delivery is handled via dynamic channel names (e.g., "channel:instance_id").
func (a *App) wakeWaitingChannelSubscribers(ctx context.Context, message *storage.ChannelMessage) {
	a.deliverWaitingChannelSubscribers(ctx, message.Channel, message)
}

// WakeChannelSubscribers makes the subscribers waiting on channel take what
// is pending for them now, instead of after a sweep finds them. Code that
// stores a message on channel through the storage in its own transaction
// calls it after the transaction commits. Each delivery is lock-first and
// records the oldest message the subscriber may receive; an instance whose
// lock another worker holds is skipped. When a delivery happens, this worker
// looks for resumable instances now.
func (a *App) WakeChannelSubscribers(ctx context.Context, channel string) {
	a.deliverWaitingChannelSubscribers(ctx, channel, nil)
}

// deliverWaitingChannelSubscribers wakes the subscribers waiting on
// channelName; trigger is the message whose publish prompted the wake, nil
// when the wake is for the channel rather than one stored message. The
// delivery itself records the oldest message its subscriber may receive.
func (a *App) deliverWaitingChannelSubscribers(ctx context.Context, channelName string, trigger *storage.ChannelMessage) {
	// Find waiting subscribers
	waitingSubs, err := a.storage.GetChannelSubscribersWaiting(ctx, channelName)
	if err != nil {
		slog.Error("error getting waiting subscribers", "error", err)
		return
	}

	if len(waitingSubs) == 0 {
		return
	}

	lockTimeoutSec := a.instanceLockLeaseSeconds()

	for _, sub := range waitingSubs {
		// Deliver using Lock-First pattern
		result, err := a.storage.DeliverChannelMessageWithLock(
			ctx,
			sub.InstanceID,
			channelName,
			trigger,
			storage.NewLockIdentity(a.config.workerID),
			lockTimeoutSec,
		)
		if err != nil {
			slog.Error("error delivering message", "instance_id", sub.InstanceID, "error", err)
			continue
		}
		if result != nil {
			a.WakeResumption() // runnable now: do not wait for the loop's backoff
		}

		// For competing mode, stop after first successful delivery
		if result != nil && sub.Mode == storage.ChannelModeCompeting {
			break
		}
	}
}

// recheckChannelWait delivers a message that is already pending when a
// run's channel wait commits. The registration checks for pending messages
// in its own transaction, and a publish wakes the waiters it finds after its
// commit, but under READ COMMITTED both checks can miss: the registration's
// check runs before the publish commits, and the publisher's scan runs
// before the registration commits. This check runs after the registration
// commits, so it sees such a publish; a publish that commits later finds
// the wait itself. Without it, the leader's requeue sweep
// (RequeueChannelWaitsWithPending, every WithStaleLockInterval) would
// deliver the message. The delivery takes the instance's lock, so it races
// safely with the publisher's own delivery.
func (a *App) recheckChannelWait(ctx context.Context, instanceID string, channels []string) {
	if a.storage == nil || (a.ctx != nil && a.ctx.Err() != nil) {
		return
	}
	// The run's context may be cancelled already; the check must still run.
	ctx = context.WithoutCancel(ctx)
	for _, channel := range channels {
		messages, err := a.storage.GetPendingChannelMessagesForInstance(ctx, instanceID, channel)
		if err != nil {
			a.logLoopError("error checking pending messages after a wait", err, "instance_id", instanceID, "channel", channel)
			continue
		}
		if len(messages) == 0 {
			continue
		}
		result, err := a.storage.DeliverChannelMessageWithLock(
			ctx, instanceID, channel, messages[0],
			storage.NewLockIdentity(a.config.workerID), a.instanceLockLeaseSeconds())
		if err != nil {
			a.logLoopError("error delivering a pending message after a wait", err, "instance_id", instanceID, "channel", channel)
			continue
		}
		if result != nil {
			a.WakeResumption()
		}
		// Delivered, or another delivery holds the lock: the wait is
		// ended or being ended either way.
		return
	}
}

// workflowResumableNotifier is the small part of PostgreSQL storage the app
// uses when a cancelled run hands an instance back at shutdown. It is an
// optional interface so the other storage drivers need no notification
// method.
type workflowResumableNotifier interface {
	NotifyWorkflowResumable(ctx context.Context, instanceID, workflowName string)
}

// afterRun runs the after-run work of instanceID. A run that ended in a
// recur is made runnable here rather than by the next leader sweep; a run
// that suspended with a deadline kicks the leader loop that fires that kind
// of deadline, so a deadline registered after the loop planned its wake is
// not forced to wait for it. When the instance is terminal, the DOWNs of
// its watchers are published now rather than by the next leader sweep, the
// watchers waiting on them are woken, and its linked children are
// cancelled. It answers nothing: a failure is logged and left to the leader
// sweep, the backstop of a process that stops in the middle of this work.
// Once shutdown has begun none of this work runs — the sweep of another
// worker is the backstop — except that PostgreSQL workers hear at once about
// an instance the cancelled run handed back.
func (a *App) afterRun(ctx context.Context, instanceID string) {
	if a.storage == nil {
		return
	}
	// Once Shutdown has begun, this worker starts no run, so an instance a
	// run leaves runnable (aborted, or restarted below after a Recur) is
	// announced to the other workers when the work below is done.
	if a.isStopping() {
		defer a.notifyHandedBackInstance(ctx, instanceID)
	}
	// A run that ended in a drain ended normally and gets the work below.
	// After the drain the runs are cancelled, and this work is left to the
	// sweeps of the workers that go on.
	if a.ctx != nil && a.ctx.Err() != nil {
		return
	}
	// The run's context may already be cancelled (the lock was lost, the
	// worker is stopping): the after-run work must not be cut short by it.
	ctx = context.WithoutCancel(ctx)
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil {
		a.logLoopError("error reading ended instance", err, "instance_id", instanceID)
		return
	}
	if instance == nil {
		return
	}

	switch instance.Status {
	case storage.StatusRecurred:
		a.restartRecurredInstance(ctx, instanceID)
	case storage.StatusWaitingForTimer:
		signalDeadlineLoop(a.timerDeadlineWake)
	case storage.StatusWaitingForMessage:
		signalDeadlineLoop(a.channelTimeoutWake)
	}
	if !storage.IsTerminalStatus(instance.Status) {
		return
	}

	downs, err := a.storage.EmitActorDownForTarget(ctx, instanceID)
	if err != nil {
		a.logLoopError("error emitting actor down notifications", err, "instance_id", instanceID)
	} else {
		for _, message := range downs {
			a.wakeWaitingChannelSubscribers(ctx, message)
		}
	}

	links, err := a.storage.ListLinkedTargets(ctx, instanceID, 100)
	if err != nil {
		a.logLoopError("error listing linked children", err, "instance_id", instanceID)
		return
	}
	a.cancelLinkedTargets(ctx, links)
}

// notifyHandedBackInstance tells PostgreSQL workers about an instance whose
// run ended at shutdown after handing its lock back. Shutdown cancels the
// run's context before this read, so both the read and the notification use
// a detached, bounded context; storage is still open because Shutdown waits
// for the run in a.wg before closing it.
func (a *App) notifyHandedBackInstance(ctx context.Context, instanceID string) {
	notifier, ok := a.storage.(workflowResumableNotifier)
	if !ok {
		return
	}
	ctx, cancel := storage.Detached(ctx)
	defer cancel()
	instance, err := a.storage.GetInstance(ctx, instanceID)
	if err != nil {
		slog.Debug("error reading handed-back instance", "instance_id", instanceID, "error", err)
		return
	}
	if instance == nil || instance.Status != storage.StatusRunning || instance.LockedBy != "" {
		return
	}
	notifier.NotifyWorkflowResumable(ctx, instance.InstanceID, instance.WorkflowName)
}

// signalDeadlineLoop leaves a wake for a deadline loop without blocking the
// run that registered the deadline. The buffer is one because one pending
// wake is enough: the loop reads the earliest deadline again either way.
func signalDeadlineLoop(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// restartRecurredInstance makes a recurred instance runnable on the worker
// whose run recurred it. It does not resume the instance in this call chain:
// a workflow that recurs without waiting would otherwise recurse without
// bound. If another run or the leader takes the lock first, that path owns
// the restart.
func (a *App) restartRecurredInstance(ctx context.Context, instanceID string) {
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(
		ctx,
		a.storage,
		instanceID,
		lockID,
		a.instanceLockLeaseSeconds(),
	)
	if err != nil {
		a.logLoopError("error locking recurred workflow", err, "instance_id", instanceID)
		return
	}
	if !acquired {
		return
	}

	if err := a.storage.UpdateInstanceStatusIfLocked(ctx, instanceID, storage.StatusRunning, "", lockID); err != nil {
		_ = storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID)
		if !errors.Is(err, storage.ErrInstanceTerminated) {
			a.logLoopError("error restarting recurred workflow", err, "instance_id", instanceID)
		}
		return
	}
	if err := storage.ReleaseLockDetached(ctx, a.storage, instanceID, lockID); err != nil {
		a.logLoopError("error releasing recurred workflow lock", err, "instance_id", instanceID)
	}
	a.WakeResumption()
}

// cancelLinkedTargets cancels the targets of linked-child monitors whose
// watcher ended. A target whose lock a run holds (the child is in the middle
// of a run) is tried again shortly (retryLinkedCancel); any other failure is
// logged. The leader sweep is the backstop for what is left.
func (a *App) cancelLinkedTargets(ctx context.Context, links []storage.MonitorLink) {
	for _, link := range links {
		reason := fmt.Sprintf("parent workflow %s ended", link.WatcherInstanceID)
		err := a.cancelWorkflow(ctx, link.TargetInstanceID, reason)
		switch {
		case errors.Is(err, errWorkflowLockedByAnotherWorker):
			a.retryLinkedCancel(link.TargetInstanceID, reason)
		case err != nil:
			a.logLoopError("error cancelling linked child", err, "instance_id", link.TargetInstanceID)
		}
	}
}

// A linked child whose cancel found its lock held is tried again after
// linkedCancelRetryMin, then twice as long each time up to
// linkedCancelRetryMax, for linkedCancelRetryFor. A run holds the lock only
// while it runs and releases it when it suspends or ends, so the cancel
// usually succeeds within moments. A child still locked after that is left
// to the leader sweep.
const (
	linkedCancelRetryMin = 50 * time.Millisecond
	linkedCancelRetryMax = time.Second
	linkedCancelRetryFor = 30 * time.Second
)

// retryLinkedCancel tries again, in the background, to cancel a linked child
// whose lock was held. One retry runs per child at a time. It is a
// background task of the app: Shutdown cancels it and waits for it, and
// before Start or once Shutdown has begun it does nothing (the sweep of a
// running worker is the backstop).
func (a *App) retryLinkedCancel(instanceID, reason string) {
	a.linkedCancelRetriesMu.Lock()
	if a.linkedCancelRetries[instanceID] {
		a.linkedCancelRetriesMu.Unlock()
		return
	}
	ctx, tracked := a.beginRun()
	if !tracked {
		a.linkedCancelRetriesMu.Unlock()
		return
	}
	a.linkedCancelRetries[instanceID] = true
	a.linkedCancelRetriesMu.Unlock()

	go func() {
		defer a.wg.Done()
		defer func() {
			a.linkedCancelRetriesMu.Lock()
			delete(a.linkedCancelRetries, instanceID)
			a.linkedCancelRetriesMu.Unlock()
		}()
		delay := linkedCancelRetryMin
		deadline := time.Now().Add(linkedCancelRetryFor)
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			instance, err := a.storage.GetInstance(ctx, instanceID)
			if err != nil {
				a.logLoopError("error reading linked child", err, "instance_id", instanceID)
				return
			}
			if instance == nil || storage.IsTerminalStatus(instance.Status) {
				return // it ended in the meantime: nothing to cancel
			}
			err = a.cancelWorkflow(ctx, instanceID, reason)
			if err == nil {
				return
			}
			if !errors.Is(err, errWorkflowLockedByAnotherWorker) {
				a.logLoopError("error cancelling linked child", err, "instance_id", instanceID)
				return
			}
			if time.Now().After(deadline) {
				a.logLoopError("linked child is still locked, leaving its cancel to the leader sweep", err, "instance_id", instanceID)
				return
			}
			delay = min(delay*2, linkedCancelRetryMax)
		}
	}()
}

// handleLivenessProbe handles the liveness probe.
func (a *App) handleLivenessProbe(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// handleReadinessProbe handles the readiness probe.
func (a *App) handleReadinessProbe(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ready := a.running && a.initialized
	a.mu.Unlock()

	if ready {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	} else {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("Not Ready"))
	}
}

// handleCancel handles workflow cancellation requests.
func (a *App) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	// Extract instance ID from path
	instanceID := r.URL.Path[len("/cancel/"):]
	if instanceID == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing instance ID"})
		return
	}

	// Parse reason from body
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	if err := a.cancelWorkflow(r.Context(), instanceID, body.Reason); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "cancelled"})
}

// Storage returns the storage instance for advanced usage.
func (a *App) Storage() storage.Storage {
	return a.storage
}

// WorkerID returns the worker ID.
func (a *App) WorkerID() string {
	return a.config.workerID
}

// ========================================
// Channel Message Handling
// ========================================

// runChannelTimeoutCheckWithContext checks for channel receive timeouts
// when the earliest one is due, falling back to its configured interval as
// the backstop for deadlines this process did not see registered.
func (a *App) runChannelTimeoutCheckWithContext(ctx context.Context) {
	defer a.wg.Done()
	a.runDeadlineLoop(ctx, a.channelTimeoutWake, a.config.messageCheckInterval,
		a.storage.NextChannelTimeout, a.checkChannelTimeouts,
		"error checking channel timeouts", "error reading next channel timeout", nil)
}

// checkChannelTimeouts handles expired channel subscriptions.
func (a *App) checkChannelTimeouts() error {
	if a.storage == nil {
		return nil
	}

	// Check for expired channel subscriptions
	expiredSubs, err := a.storage.FindExpiredChannelSubscriptions(a.ctx, a.config.maxMessagesPerBatch)
	if err != nil {
		return fmt.Errorf("failed to find expired channel subscriptions: %w", err)
	}

	var wg sync.WaitGroup
	for _, sub := range expiredSubs {
		if a.ctx.Err() != nil {
			break
		}

		if err := a.messageSem.Acquire(a.ctx, 1); err != nil {
			break
		}

		wg.Add(1)
		go func(sub *storage.ChannelSubscription) {
			defer wg.Done()
			defer a.messageSem.Release(1)

			if err := a.handleChannelTimeout(sub); err != nil {
				a.logLoopError("error handling channel timeout", err, "instance_id", sub.InstanceID)
			}
		}(sub)
	}

	wg.Wait()
	return nil
}

// handleChannelTimeout handles a timed-out channel subscription.
// Instead of failing the workflow directly, we record the timeout error in history
// and set the workflow to 'running' so it can be resumed and handle the error gracefully.
func (a *App) handleChannelTimeout(sub *storage.ChannelSubscription) error {
	// Try to acquire lock
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(
		a.ctx,
		a.storage,
		sub.InstanceID,
		lockID,
		a.instanceLockLeaseSeconds(),
	)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}

	// The timeout belongs to one wait: it fires only while that wait is still
	// the instance's current one. A delivery, a requeue or a cancel may have
	// ended it between the scan and this lock; a stale timeout must neither
	// record into the instance's history nor bring it back to running.
	instance, err := a.storage.GetInstance(a.ctx, sub.InstanceID)
	if err != nil {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, sub.InstanceID, lockID)
		return err
	}
	current, err := a.storage.GetChannelSubscription(a.ctx, sub.InstanceID, sub.Channel)
	if err != nil {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, sub.InstanceID, lockID)
		return err
	}
	// Same wait = same activity id and same deadline as the scan saw (a
	// replayed Receive re-registers the same activity id with a new deadline);
	// the scan already compared that deadline with the database clock.
	if instance == nil || current == nil || current.ActivityID != sub.ActivityID ||
		current.TimeoutAt == nil || sub.TimeoutAt == nil || !current.TimeoutAt.Equal(*sub.TimeoutAt) {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, sub.InstanceID, lockID)
		return nil
	}
	if instance.Status != storage.StatusWaitingForMessage {
		// The wait outlived its instance's suspension (the instance resumed
		// or terminated without clearing it): drop it.
		err := a.storage.ClearChannelWaitingState(a.ctx, sub.InstanceID, sub.Channel)
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, sub.InstanceID, lockID)
		return err
	}
	workflowName := instance.WorkflowName
	a.hooks.OnEventTimeout(a.ctx, hooks.EventTimeoutInfo{
		InstanceID:   sub.InstanceID,
		WorkflowName: workflowName,
		EventType:    sub.Channel,
	})

	// Record timeout error in history using the activity_id from the subscription
	// This allows Receive to return the timeout error when the workflow resumes
	activityID := sub.ActivityID
	if activityID == "" {
		activityID = fmt.Sprintf("receive_%s:timeout", sub.Channel)
	}

	timeoutErr := &ChannelMessageTimeoutError{
		InstanceID:  sub.InstanceID,
		ChannelName: sub.Channel,
	}
	errJSON, _ := json.Marshal(timeoutErr.Error())

	historyEvent := &storage.HistoryEvent{
		InstanceID: sub.InstanceID,
		ActivityID: activityID,
		EventType:  storage.HistoryMessageTimeout,
		EventData:  errJSON,
		DataType:   "json",
	}
	// Record the timeout, end the wait and mark the instance runnable in one
	// transaction: a crash in between must not leave it waiting_for_message
	// with no wait left for a delivery, a timeout or the requeue to find.
	err = a.fireReceiveTimeout(historyEvent, sub.Channel, lockID)
	_ = storage.ReleaseLockDetached(a.ctx, a.storage, sub.InstanceID, lockID)
	if errors.Is(err, storage.ErrInstanceTerminated) {
		return nil // cancelled meanwhile
	}
	if err == nil {
		a.WakeResumption() // runnable now: do not wait for the loop's backoff
	}
	return err
}

func (a *App) fireReceiveTimeout(ev *storage.HistoryEvent, channel, lockID string) (err error) {
	txCtx, err := a.storage.BeginTransaction(a.ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = a.storage.RollbackTransaction(txCtx)
		}
	}()
	if err := a.storage.AppendHistoryIfLocked(txCtx, ev, lockID); err != nil {
		return fmt.Errorf("failed to record timeout error: %w", err)
	}
	if err := a.storage.ClearChannelWaitingState(txCtx, ev.InstanceID, channel); err != nil {
		return err
	}
	if err := a.storage.UpdateInstanceStatusIfLocked(txCtx, ev.InstanceID, storage.StatusRunning, "", lockID); err != nil {
		return err
	}
	return a.storage.CommitTransaction(txCtx)
}

// ========================================
// Recur Handling
// ========================================

// runRecurCheckWithContext periodically checks for recurred workflows with a cancellable context.
func (a *App) runRecurCheckWithContext(ctx context.Context) {
	defer a.wg.Done()

	ticker := time.NewTicker(addJitter(a.config.recurCheckInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.checkRecurredWorkflows(); err != nil {
				a.logLoopError("error checking recurred workflows", err)
			}
		}
	}
}

// checkRecurredWorkflows restarts workflows that have been marked as recurred.
func (a *App) checkRecurredWorkflows() error {
	if a.storage == nil {
		return nil
	}

	// Find recurred workflows
	opts := storage.ListInstancesOptions{
		StatusFilter: storage.StatusRecurred,
		Limit:        50,
	}
	result, err := a.storage.ListInstances(a.ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to find recurred workflows: %w", err)
	}

	var wg sync.WaitGroup
	for _, instance := range result.Instances {
		if a.ctx.Err() != nil {
			break
		}

		if err := a.resumptionSem.Acquire(a.ctx, 1); err != nil {
			break
		}

		wg.Add(1)
		ctx, slot := a.newRunSlot(func() { a.resumptionSem.Release(1); wg.Done() })
		go func(instance *storage.WorkflowInstance) {
			defer slot.end()

			if err := a.handleRecurredWorkflow(ctx, instance); err != nil {
				a.logLoopError("error handling recurred workflow", err, "instance_id", instance.InstanceID)
			}
		}(instance)
	}

	wg.Wait()
	return nil
}

// handleRecurredWorkflow restarts a recurred workflow.
// The run it resumes gets ctx (a.ctx with the loop's run slot).
func (a *App) handleRecurredWorkflow(ctx context.Context, instance *storage.WorkflowInstance) error {
	// Try to acquire lock
	lockID := storage.NewLockIdentity(a.config.workerID)
	acquired, err := storage.AcquireLockOrRelease(
		a.ctx,
		a.storage,
		instance.InstanceID,
		lockID,
		a.instanceLockLeaseSeconds(),
	)
	if err != nil {
		return err
	}
	if !acquired {
		return nil
	}

	// Update status back to running
	if err := a.storage.UpdateInstanceStatusIfLocked(a.ctx, instance.InstanceID, storage.StatusRunning, "", lockID); err != nil {
		_ = storage.ReleaseLockDetached(a.ctx, a.storage, instance.InstanceID, lockID)
		return fmt.Errorf("failed to update status: %w", err)
	}

	// Resume the workflow (it will replay from the recur event and continue)
	_ = storage.ReleaseLockDetached(a.ctx, a.storage, instance.InstanceID, lockID)
	return a.resumeWorkflow(ctx, instance.InstanceID)
}

// ========================================
// Workflow Resumption (Load Balancing)
// ========================================

// runWorkflowResumption periodically checks for workflows ready to be resumed.
// This task finds workflows with status='running' that don't have an active lock
// (e.g., after message delivery) and resumes them. This is essential for load
// balancing in multi-worker environments - any worker can pick up and resume
// the workflow, not just the one that delivered the message. A claim that fills
// every free resumption slot goes round again at once; the next round waits for
// a run to free a slot. Lesser claims wait the base interval, and empty ones
// back off, reducing DB load when no work is available.
func (a *App) runWorkflowResumption() {
	defer a.wg.Done()

	consecutiveEmpty := 0

	for {
		select {
		case <-a.ctx.Done():
			return
		default:
		}

		count, filledEverySlot, err := a.resumeResumableWorkflows()
		switch {
		case err != nil:
			a.logLoopError("error resuming workflows", err)
			consecutiveEmpty = 0
		case filledEverySlot:
			consecutiveEmpty = 0
			continue
		case count == 0:
			consecutiveEmpty++
		default:
			consecutiveEmpty = 0
		}

		// Calculate adaptive backoff
		backoff := workflowResumptionBackoff(a.config.workflowResumptionInterval, a.config.maxWorkflowResumptionInterval, consecutiveEmpty)
		waitTime := addJitterFraction(backoff, 0.3)

		// Wait with optional NOTIFY wake
		select {
		case <-a.resumeWakeEvent:
			consecutiveEmpty = 0
			slog.Debug("workflow resumption woken by NOTIFY")
		case <-time.After(waitTime):
		case <-a.ctx.Done():
			return
		}
	}
}

// WakeResumption makes this worker look for resumable instances now,
// instead of after its poll interval (which grows while there is no work).
// Code that makes an instance resumable outside a workflow, such as an
// integration that writes to storage directly, calls it after its
// transaction commits.
func (a *App) WakeResumption() {
	select {
	case a.resumeWakeEvent <- struct{}{}:
	default:
	}
}

// logLoopError logs an error of a background loop, after the key-value pairs
// in args. Once the app shuts down, its context is cancelled and so are the
// queries of the loops: such an error is logged at debug level only.
func (a *App) logLoopError(msg string, err error, args ...any) {
	attrs := make([]any, 0, len(args)+2)
	attrs = append(attrs, args...)
	attrs = append(attrs, "error", err)
	if a.ctx != nil && a.ctx.Err() != nil {
		slog.Debug(msg, attrs...)
		return
	}
	slog.Error(msg, attrs...)
}

// runSlot is the share of a background loop's concurrency that a run the
// loop resumes holds: a unit of the loop's semaphore, together with whatever
// the loop uses to wait for the run (a place in its batch, or a place in the
// app's WaitGroup for the resumption loop). A run that is about to wait a
// long time in its process gives both back (WorkflowContext.Detach) and goes
// on without holding back the runs after it; Shutdown waits for it as for
// the loops.
type runSlot struct {
	app      *App
	mu       sync.Mutex
	free     func() // gives back the unit and the place
	detached bool
	ended    bool
}

type runSlotKey struct{}

// newRunSlot is the slot of a run a loop resumes: the run gets the returned
// context, and the loop's goroutine calls end when the run returns.
func (a *App) newRunSlot(free func()) (context.Context, *runSlot) {
	s := &runSlot{app: a, free: free}
	return context.WithValue(a.ctx, runSlotKey{}, s), s
}

func (s *runSlot) detach() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.detached || s.ended {
		return
	}
	s.detached = true
	// The loop goroutine that started the run is one of the app's, so the
	// counter is above zero and Add may race with Shutdown's Wait.
	s.app.wg.Add(1)
	s.free()
}

func (s *runSlot) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.ended = true
	if s.detached {
		// The loop polled on and backed off while the run went on. Wake it
		// when the run ends, or an instance made resumable by another
		// process (a signal right after the run suspends, say) waits out
		// the backoff.
		s.app.WakeResumption()
		s.app.wg.Done()
		return
	}
	s.free()
}

// resumeResumableWorkflows claims at most as many ready workflows as it can
// start in free resumption slots, starts one run for each, and returns
// without waiting for the runs. It returns how many it claimed and whether
// the claim filled every slot it had.
func (a *App) resumeResumableWorkflows() (claimed int, filledEverySlot bool, err error) {
	if a.storage == nil || a.isStopping() || (a.ctx != nil && a.ctx.Err() != nil) {
		return 0, false, nil
	}

	// Claim resumable workflows of the kinds this worker runs in one atomic
	// batch: concurrent workers take disjoint sets instead of all racing to
	// claim the same head rows. Kinds this worker does not run are left for
	// the workers that run them.
	versions := a.registeredWorkflowVersions()
	if len(versions) == 0 {
		return 0, false, nil
	}

	// Wait for one slot, then take every other slot free now, up to the
	// batch limit. Instances beyond these slots are left unlocked for an
	// idle worker instead of staying leased here while their runs wait.
	if err := a.resumptionSem.Acquire(a.ctx, 1); err != nil {
		return 0, false, err
	}
	slots := 1
	for slots < a.config.maxWorkflowsPerBatch && a.resumptionSem.TryAcquire(1) {
		slots++
	}
	releaseSlots := func(n int) {
		if n > 0 {
			a.resumptionSem.Release(int64(n))
		}
	}

	claimEpoch := storage.NewLockIdentity(a.config.workerID)
	// The claim runs apart from the app's cancel: a claim cut short at
	// shutdown can have committed, and only claims the app sees can be handed
	// back (below) instead of staying leased until the lease expires.
	claimCtx, cancelClaim := storage.Detached(a.ctx)
	workflows, err := a.storage.ClaimResumableWorkflows(claimCtx, claimEpoch, versions, a.instanceLockLeaseSeconds(), slots)
	cancelClaim()
	if err != nil {
		releaseSlots(slots)
		return 0, false, fmt.Errorf("failed to claim resumable workflows: %w", err)
	}
	filledEverySlot = len(workflows) == slots

	// Slots no claim filled go back at once. When the claim filled none, that
	// is all of them.
	releaseSlots(slots - len(workflows))
	if len(workflows) == 0 {
		return 0, false, nil
	}

	// On shutdown the claims not started are handed back instead of waiting
	// out their lease.
	if a.isStopping() || (a.ctx != nil && a.ctx.Err() != nil) {
		for _, wf := range workflows {
			_ = storage.ReleaseLockDetached(a.ctx, a.storage, wf.InstanceID, claimEpoch)
		}
		releaseSlots(len(workflows))
		return len(workflows), filledEverySlot, nil
	}

	for _, wf := range workflows {
		// The loop's goroutine is itself counted in a.wg, so the counter is
		// above zero and this Add may race with Shutdown's Wait.
		a.wg.Add(1)
		ctx, slot := a.newRunSlot(func() { a.resumptionSem.Release(1); a.wg.Done() })
		go func(wf *storage.ResumableWorkflow) {
			defer slot.end()

			// The claim is already ours. When this worker cannot run the
			// instance (another code version, say), resumeWorkflowWithLockID
			// frees the lease for a worker that can.
			err := a.resumeWorkflowWithLockID(ctx, wf.InstanceID, claimEpoch)
			if err != nil && !errors.Is(err, ErrSourceHashMismatch) {
				slog.Debug("resume failed", "instance_id", wf.InstanceID, "error", err)
			}
			if err != nil && a.holdBackRetry(ctx, wf.InstanceID) {
				return // the hold wakes the loop when it ends
			}
			// Wake the loop, which may be backing off, as the end of a
			// batch did: an instance another process made runnable while
			// the run went on (a signal right after the run suspended,
			// say) must not wait out the backoff.
			a.WakeResumption()
		}(wf)
	}

	return len(workflows), filledEverySlot, nil
}

// ========================================
// Channel Message Cleanup
// ========================================

// runChannelCleanupWithContext periodically cleans up old channel messages with a cancellable context.
func (a *App) runChannelCleanupWithContext(ctx context.Context) {
	defer a.wg.Done()

	ticker := time.NewTicker(addJitter(a.config.channelCleanupInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Leader runs directly (no singleton runner needed when using leader election)
			if err := a.cleanupChannelMessages(); err != nil {
				a.logLoopError("error cleaning up channel messages", err)
			}
		}
	}
}

// cleanupChannelMessages removes old channel messages.
func (a *App) cleanupChannelMessages() error {
	if a.storage == nil {
		return nil
	}

	if err := a.storage.CleanupOldChannelMessages(a.ctx, a.config.channelMessageRetention); err != nil {
		return fmt.Errorf("failed to cleanup channel messages: %w", err)
	}

	return nil
}

// workflowSourceHash answers the source hash this app registered for a
// workflow ("" when none). Nil-safe for contexts without an app.
func (a *App) workflowSourceHash(name string) string {
	if a == nil {
		return ""
	}
	a.workflowRunnersMu.RLock()
	defer a.workflowRunnersMu.RUnlock()
	return a.workflowHashes[name]
}
