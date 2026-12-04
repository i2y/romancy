package romancy

import (
	"io/fs"
	"time"

	"github.com/i2y/romancy/hooks"
)

// Option configures an App.
type Option func(*appConfig)

// appConfig holds the configuration for an App.
type appConfig struct {
	// Database
	databaseURL string

	// Service identity
	serviceName     string
	workerID        string
	exclusiveWorker bool

	// Features
	outboxEnabled     bool
	outboxInterval    time.Duration
	outboxBatchSize   int
	outboxSendTimeout time.Duration
	brokerURL         string

	// PostgreSQL LISTEN/NOTIFY
	useListenNotify      *bool         // nil = auto-detect, true = force enable, false = force disable
	notifyReconnectDelay time.Duration // Delay before reconnecting after connection failure

	// Background task intervals
	staleLockInterval             time.Duration
	staleLockTimeout              time.Duration
	timerCheckInterval            time.Duration
	eventTimeoutInterval          time.Duration
	messageCheckInterval          time.Duration
	recurCheckInterval            time.Duration
	channelCleanupInterval        time.Duration
	channelMessageRetention       time.Duration
	workflowResumptionInterval    time.Duration
	maxWorkflowResumptionInterval time.Duration

	// Concurrency control
	maxConcurrentResumptions int
	maxConcurrentTimers      int
	maxConcurrentMessages    int

	// Batch sizes for background tasks
	maxWorkflowsPerBatch int
	maxTimersPerBatch    int
	maxMessagesPerBatch  int

	// Leader election configuration
	leaderHeartbeatInterval time.Duration
	leaderLeaseDuration     time.Duration

	// Hooks
	hooks hooks.WorkflowHooks

	// Shutdown
	shutdownTimeout      time.Duration
	shutdownDrainTimeout time.Duration

	// Migration settings
	autoMigrate  bool  // Whether to run migrations on startup (default: true)
	migrationsFS fs.FS // Optional custom migrations filesystem

	// capabilityKey derives capability secrets (see WithCapabilityKey).
	capabilityKey []byte
}

// capabilityKeyEnv names the environment variable a capability key is read
// from when WithCapabilityKey is not given (shared with edda and shikibu).
const capabilityKeyEnv = "DURAX_CAPABILITY_KEY"

// defaultConfig returns the default configuration.
func defaultConfig() *appConfig {
	return &appConfig{
		databaseURL:                "file:romancy.db",
		serviceName:                "romancy-service",
		outboxEnabled:              false,
		outboxInterval:             1 * time.Second,
		outboxBatchSize:            100,
		useListenNotify:            nil, // auto-detect
		notifyReconnectDelay:       60 * time.Second,
		staleLockInterval:          60 * time.Second,
		staleLockTimeout:           300 * time.Second, // 5 minutes
		timerCheckInterval:         10 * time.Second,
		eventTimeoutInterval:       30 * time.Second,
		messageCheckInterval:       5 * time.Second,
		recurCheckInterval:         5 * time.Second,
		channelCleanupInterval:     300 * time.Second,
		channelMessageRetention:    24 * time.Hour,
		workflowResumptionInterval: 1 * time.Second, // Same as Edda
		maxConcurrentResumptions:   10,
		maxConcurrentTimers:        10,
		maxConcurrentMessages:      10,
		maxWorkflowsPerBatch:       100,
		maxTimersPerBatch:          100,
		maxMessagesPerBatch:        100,
		leaderHeartbeatInterval:    15 * time.Second,
		leaderLeaseDuration:        45 * time.Second,
		shutdownTimeout:            30 * time.Second,
		hooks:                      &hooks.NoOpHooks{},
		autoMigrate:                true,
	}
}

// WithCapabilityKey sets the key capability secrets are derived from: the
// secret of a capability issued by IssueCapability is
// hex(HMAC-SHA256(key, capability ID)). With a key, workflow history records
// a capability's ID, kind and target but never its token, and a replay
// derives the token again, so the key must stay the same while instances
// that issued capabilities are alive (a run that needs a token and finds no
// key stops and is retried). Without this option the value of the
// DURAX_CAPABILITY_KEY environment variable is the key; without either,
// secrets are random and the issued token is part of workflow history.
func WithCapabilityKey(key []byte) Option {
	return func(c *appConfig) {
		c.capabilityKey = append([]byte(nil), key...)
	}
}

// WithDatabase sets the database connection URL.
// Supported formats:
//   - SQLite: "file:path/to/db.db" or "sqlite://path/to/db.db"
//   - PostgreSQL: "postgres://user:pass@host:port/dbname"
func WithDatabase(url string) Option {
	return func(c *appConfig) {
		c.databaseURL = url
	}
}

// WithAutoMigrate enables or disables automatic database migrations on startup.
//
// When enabled (default), romancy will automatically apply pending dbmate-compatible
// migrations from the embedded schema/db/migrations/ directory during App.Start().
//
// This is compatible with the dbmate CLI tool and uses the same schema_migrations
// table for tracking applied migrations.
//
// Set to false if you prefer to manage migrations manually using dbmate CLI:
//
//	dbmate -d schema/db/migrations/sqlite up
func WithAutoMigrate(enabled bool) Option {
	return func(c *appConfig) {
		c.autoMigrate = enabled
	}
}

// WithMigrationsFS sets a custom filesystem for database migrations.
//
// By default, romancy uses embedded migrations from schema/db/migrations/.
// Use this option to provide custom migrations from a different source.
//
// The filesystem should contain subdirectories for each database type:
//   - sqlite/
//   - postgresql/
//   - mysql/
//
// Each subdirectory should contain .sql files in dbmate format with
// -- migrate:up and -- migrate:down sections.
func WithMigrationsFS(migrationsFS fs.FS) Option {
	return func(c *appConfig) {
		c.migrationsFS = migrationsFS
	}
}

// WithServiceName sets the service name for identification.
func WithServiceName(name string) Option {
	return func(c *appConfig) {
		c.serviceName = name
	}
}

// WithWorkerID sets a custom worker ID.
// If not set, a UUID will be generated.
func WithWorkerID(id string) Option {
	return func(c *appConfig) {
		c.workerID = id
		c.exclusiveWorker = false
	}
}

// WithExclusiveWorkerID sets the worker ID and promises that at most one
// running App uses it at a time. At Start, before any background task, the
// App releases the locks still held under this ID, which only an earlier
// process can have left: the instance locks of Go workflow instances and the
// leader lock. They are not left to wait for their leases. Start returns an
// error if the ID is empty or contains '#'. WithWorkerID and
// WithExclusiveWorkerID override each other; the last one applies.
func WithExclusiveWorkerID(id string) Option {
	return func(c *appConfig) {
		c.workerID = id
		c.exclusiveWorker = true
	}
}

// WithOutbox enables the transactional outbox pattern.
func WithOutbox(enabled bool) Option {
	return func(c *appConfig) {
		c.outboxEnabled = enabled
	}
}

// WithOutboxInterval sets the interval for the outbox relayer.
func WithOutboxInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.outboxInterval = d
	}
}

// WithOutboxBatchSize sets the batch size for outbox processing.
func WithOutboxBatchSize(size int) Option {
	return func(c *appConfig) {
		c.outboxBatchSize = size
	}
}

// WithOutboxSendTimeout sets how long one outbox send may take before it is
// failed and the event returns to pending for a later attempt. Values up to
// zero use the default, 30 seconds.
func WithOutboxSendTimeout(d time.Duration) Option {
	return func(c *appConfig) {
		c.outboxSendTimeout = d
	}
}

// WithBrokerURL sets the CloudEvents broker URL for outbox event publishing.
// Example: "http://broker-ingress.knative-eventing.svc.cluster.local/default/default"
func WithBrokerURL(url string) Option {
	return func(c *appConfig) {
		c.brokerURL = url
	}
}

// WithStaleLockInterval sets the interval for stale lock cleanup.
func WithStaleLockInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.staleLockInterval = d
	}
}

// WithStaleLockTimeout sets the lease of a worker's lock on a workflow
// instance. A run renews it every fifth of the lease; when a worker crashes,
// other workers take its instances over once the lease runs out. A task
// claim older than it is reclaimed. Values under 5 seconds are raised to 5
// seconds (storage counts a lease in whole seconds). Default: 5 minutes.
func WithStaleLockTimeout(d time.Duration) Option {
	return func(c *appConfig) {
		if d < 5*time.Second {
			d = 5 * time.Second
		}
		c.staleLockTimeout = d
	}
}

// WithTimerCheckInterval sets the interval for checking expired timers.
func WithTimerCheckInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.timerCheckInterval = d
	}
}

// WithEventTimeoutInterval sets the interval for checking event timeouts.
func WithEventTimeoutInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.eventTimeoutInterval = d
	}
}

// WithHooks sets the workflow lifecycle hooks.
func WithHooks(h hooks.WorkflowHooks) Option {
	return func(c *appConfig) {
		c.hooks = h
	}
}

// WithShutdownTimeout sets the timeout for graceful shutdown.
func WithShutdownTimeout(d time.Duration) Option {
	return func(c *appConfig) {
		c.shutdownTimeout = d
	}
}

// WithShutdownDrainTimeout sets how long Shutdown lets runs in progress
// finish their current activity before it cancels them. A run that reaches
// new work during the drain stops there instead, leaving its instance
// running for another worker. Values up to zero mean no drain. The drain is
// part of the shutdown deadline set by WithShutdownTimeout.
func WithShutdownDrainTimeout(d time.Duration) Option {
	return func(c *appConfig) {
		if d < 0 {
			d = 0
		}
		c.shutdownDrainTimeout = d
	}
}

// WithMessageCheckInterval sets the interval for checking channel message subscriptions.
func WithMessageCheckInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.messageCheckInterval = d
	}
}

// WithRecurCheckInterval sets the interval for checking recurred workflows.
func WithRecurCheckInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.recurCheckInterval = d
	}
}

// WithChannelCleanupInterval sets the interval for cleaning up old channel messages.
func WithChannelCleanupInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.channelCleanupInterval = d
	}
}

// WithChannelMessageRetention sets how long to keep channel messages before cleanup.
func WithChannelMessageRetention(d time.Duration) Option {
	return func(c *appConfig) {
		c.channelMessageRetention = d
	}
}

// WithWorkflowResumptionInterval sets the interval for the workflow resumption task.
// This task finds workflows with status='running' that don't have an active lock
// and resumes them. This is essential for load balancing in multi-worker environments.
// An instance whose resumed run ended without an outcome (an aborted run) stays
// locked for one interval before any worker can claim it again.
// Default: 1 second (same as Edda).
func WithWorkflowResumptionInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.workflowResumptionInterval = d
	}
}

// WithMaxWorkflowResumptionInterval sets the ceiling of the resumption
// loop's idle wait. While claims come back empty, the wait doubles from the
// base interval (WithWorkflowResumptionInterval) up to this ceiling, plus up
// to 30% jitter. The ceiling also bounds how long an idle worker can take to
// pick up an instance whose lease expired after another worker crashed. A
// value below the base interval means the base. When unset or not positive,
// the ceiling is min(32 times the base interval, 60 seconds), the behavior
// from before this option existed.
func WithMaxWorkflowResumptionInterval(d time.Duration) Option {
	return func(c *appConfig) {
		c.maxWorkflowResumptionInterval = d
	}
}

// WithMaxConcurrentResumptions sets the maximum number of concurrent workflow resumptions.
// This limits goroutine spawning in background tasks to prevent resource exhaustion.
// Default: 10.
func WithMaxConcurrentResumptions(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxConcurrentResumptions = n
		}
	}
}

// WithMaxConcurrentTimers sets the maximum number of concurrent timer handlers.
// Default: 10.
func WithMaxConcurrentTimers(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxConcurrentTimers = n
		}
	}
}

// WithMaxConcurrentMessages sets the maximum number of concurrent message handlers.
// Default: 10.
func WithMaxConcurrentMessages(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxConcurrentMessages = n
		}
	}
}

// WithLeaderHeartbeatInterval sets the interval for leader election heartbeat.
// The leader will renew its lease at this interval.
// Default: 15 seconds.
func WithLeaderHeartbeatInterval(d time.Duration) Option {
	return func(c *appConfig) {
		if d > 0 {
			c.leaderHeartbeatInterval = d
		}
	}
}

// WithLeaderLeaseDuration sets the duration for which a leader holds its lease.
// Should be at least 3x the heartbeat interval to allow for missed heartbeats.
// Default: 45 seconds.
func WithLeaderLeaseDuration(d time.Duration) Option {
	return func(c *appConfig) {
		if d > 0 {
			c.leaderLeaseDuration = d
		}
	}
}

// WithListenNotify configures PostgreSQL LISTEN/NOTIFY usage.
// - nil (default): auto-detect based on database URL (enabled for PostgreSQL)
// - true: force enable (fails if not PostgreSQL)
// - false: force disable (use polling only)
func WithListenNotify(enabled *bool) Option {
	return func(c *appConfig) {
		c.useListenNotify = enabled
	}
}

// WithNotifyReconnectDelay sets the delay before reconnecting
// after a LISTEN/NOTIFY connection failure. Default: 60 seconds.
func WithNotifyReconnectDelay(d time.Duration) Option {
	return func(c *appConfig) {
		c.notifyReconnectDelay = d
	}
}

// WithMaxWorkflowsPerBatch sets the most instances one resumption claim
// takes. A claim never takes more than the free resumption slots. Default: 100.
func WithMaxWorkflowsPerBatch(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxWorkflowsPerBatch = n
		}
	}
}

// WithMaxTimersPerBatch sets the maximum number of timers
// to process per polling cycle. Default: 100.
func WithMaxTimersPerBatch(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxTimersPerBatch = n
		}
	}
}

// WithMaxMessagesPerBatch sets the maximum number of channel messages
// to process per polling cycle. Default: 100.
func WithMaxMessagesPerBatch(n int) Option {
	return func(c *appConfig) {
		if n > 0 {
			c.maxMessagesPerBatch = n
		}
	}
}
