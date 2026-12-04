---
title: "Configuration Reference"
---

This page provides a comprehensive reference for all configuration options available when creating a Romancy `App`.

## Basic Configuration

```go
app := romancy.NewApp(
	romancy.WithDatabase("postgres://user:password@localhost/workflows"),
	romancy.WithWorkerID("worker-1"),
	romancy.WithServiceName("my-service"),
)
```

## Database Configuration

### WithDatabase(url)

Sets the database connection URL.

```go
// SQLite (default)
romancy.WithDatabase("file:romancy.db")
romancy.WithDatabase(":memory:")  // in-memory for testing

// PostgreSQL
romancy.WithDatabase("postgres://user:password@localhost:5432/dbname")

// MySQL 8.0+
romancy.WithDatabase("mysql://user:password@localhost:3306/dbname")
```

**Default**: `"file:romancy.db"`

**Session settings**: Romancy writes timestamps in UTC and compares them with database-side `NOW()`, so it pins the session time zone to UTC: `timezone=UTC` on PostgreSQL, and `time_zone='+00:00'` with `loc=UTC` on MySQL. Leave these out of the URL, or set them to UTC. On a server whose default zone is not UTC, any other value shifts lease expiries and deadlines by the zone offset.

On MySQL, Romancy also adds `parseTime=true` and `clientFoundRows=true`. With `clientFoundRows`, an UPDATE reports the rows it matched rather than the rows it changed. Lock acquisition, lease refresh and fenced writes depend on that, so do not override it.

MySQL sessions also run at `READ COMMITTED` (`transaction_isolation='READ-COMMITTED'`), PostgreSQL's default. Romancy's locking protocols assume it: MySQL's default `REPEATABLE READ` would serve stale snapshots and take gap locks. Do not override it either.

MySQL compares identifiers (instance IDs, channel names, actor names, FS paths) under the database's collation. The default, `utf8mb4_0900_ai_ci`, ignores case and accents, so `"Orders"` and `"orders"` are one channel there and two on PostgreSQL and SQLite. For byte-exact comparison, create the database with `COLLATE utf8mb4_0900_bin`; do not change the collation of single columns.

### WithAutoMigrate(enabled)

Enables or disables automatic database migration on startup.

```go
// Default: auto-migration enabled
app := romancy.NewApp(
	romancy.WithDatabase("postgres://user:password@localhost/db"),
)
```

```go
// Disable auto-migration
app := romancy.NewApp(
	romancy.WithDatabase("postgres://user:password@localhost/db"),
	romancy.WithAutoMigrate(false),
)
```

**Default**: `true` (enabled)

When enabled, Romancy automatically applies pending [dbmate](https://github.com/amacneil/dbmate)-compatible migrations during `app.Start()`. Migration files are embedded in the binary, so no external files are needed at runtime.

See [Database Migrations](#database-migrations) section below for details.

### WithMigrationsFS(fs)

Sets a custom filesystem for database migrations.

```go
import "embed"

//go:embed custom_migrations
var customMigrations embed.FS

app := romancy.NewApp(
	romancy.WithDatabase("postgres://..."),
	romancy.WithMigrationsFS(customMigrations),
)
```

**Default**: Embedded migrations from `schema/db/migrations/`

## Worker Configuration

### WithWorkerID(id)

Sets a custom worker ID for identification.

```go
romancy.WithWorkerID("worker-1")
romancy.WithWorkerID(os.Getenv("HOSTNAME"))  // Use pod name in K8s
```

**Default**: Auto-generated UUID

The worker ID names the worker in logs and lifecycle hooks. Locks are still per process: two processes configured with the same worker ID hold distinct instance locks and cannot hold the leader lock at the same time.

### WithExclusiveWorkerID(id)

Sets the worker ID and promises that only one running App uses it at a time. A process restarted with the same ID then takes back at once the locks its earlier process left, instead of waiting for their leases.

```go
// Kubernetes: the pod name
romancy.WithExclusiveWorkerID(os.Getenv("POD_NAME"))
// Fly.io: the Machine ID
romancy.WithExclusiveWorkerID(os.Getenv("FLY_MACHINE_ID"))
```

On Kubernetes, pass the pod name in with the Downward API:

```yaml
env:
  - name: POD_NAME
    valueFrom:
      fieldRef:
        fieldPath: metadata.name
```

A pod name and a Fly Machine ID each belong to one running process at a time. A container that crashes and restarts in its pod, a StatefulSet pod replaced under the same name, and a restarted Machine keep the ID, so the new process gets its instances back without waiting. A pod that a Deployment replaces has a new name and has nothing to take back.

Do not use an ID that two running Apps can share: a service name, a value every replica reads from the same configuration, the hostname of a pod with `hostNetwork` (that is the node's name), or one pod name used by two containers of the pod or by two Apps in one process. Kubernetes keeps a pod name to one pod, unless the pod is force-deleted while its node is unreachable.

At `Start`, before any background task starts, Romancy releases the locks still held under this ID: the instance locks of Go workflow instances and the leader lock. The instances are left as a graceful shutdown would have left them, and the workers pick them up. Outbox events that the earlier process claimed are not included; the relayer claims them again after 5 minutes. `Start` returns an error if the ID is empty (an environment variable that is not set, for example) or contains `#`.

If two running Apps do use the same ID, the later one's `Start` takes the earlier one's locks. The earlier App's runs lose their locks and stop, and fencing rejects their database writes. Effects outside the database can happen twice, as they can when a lease runs out.

### WithServiceName(name)

Sets the service name for identification.

```go
romancy.WithServiceName("order-service")
```

**Default**: `"romancy-service"`

## Outbox Configuration

For the transactional outbox pattern. See [Transactional Outbox](../core-features/transactional-outbox.md) for details.

### WithOutbox(enabled)

Enables the transactional outbox pattern.

```go
romancy.WithOutbox(true)
```

**Default**: `false`

### WithBrokerURL(url)

Sets the CloudEvents broker URL for event publishing.

```go
romancy.WithBrokerURL("http://broker-ingress.knative-eventing.svc.cluster.local/default/default")
```

**Default**: `""` (empty)

### WithOutboxInterval(duration)

Sets the polling interval for the outbox relayer.

```go
romancy.WithOutboxInterval(500 * time.Millisecond)  // More frequent polling
```

**Default**: `1 * time.Second`

### WithOutboxBatchSize(size)

Sets the batch size for outbox processing.

```go
romancy.WithOutboxBatchSize(50)
```

**Default**: `100`

### WithOutboxSendTimeout(duration)

Sets how long one send to the broker may take. A send that reaches the timeout is a failed attempt: the event returns to `pending` and a later poll sends it again.

```go
romancy.WithOutboxSendTimeout(10 * time.Second)
```

**Default**: `30 * time.Second`

## PostgreSQL LISTEN/NOTIFY

For real-time event delivery with PostgreSQL. See [PostgreSQL LISTEN/NOTIFY](../core-features/events/postgres-notify.md) for details.

### WithListenNotify(enabled)

Configures PostgreSQL LISTEN/NOTIFY usage.

```go
// Auto-detect (default) - enabled for PostgreSQL, disabled for others
romancy.WithListenNotify(nil)

// Force enable
enabled := true
romancy.WithListenNotify(&enabled)

// Force disable (polling only)
disabled := false
romancy.WithListenNotify(&disabled)
```

**Default**: `nil` (auto-detect)

### WithNotifyReconnectDelay(duration)

Sets the delay before reconnecting after a LISTEN/NOTIFY connection failure.

```go
romancy.WithNotifyReconnectDelay(30 * time.Second)
```

**Default**: `60 * time.Second`

## Performance Tuning

### Concurrency Limits

Control the number of concurrent goroutines for background tasks.

```go
romancy.WithMaxConcurrentResumptions(20)  // Max concurrent workflow resumptions
romancy.WithMaxConcurrentTimers(20)       // Max concurrent timer handlers
romancy.WithMaxConcurrentMessages(20)     // Max concurrent message handlers
```

| Option | Description | Default |
|--------|-------------|---------|
| `WithMaxConcurrentResumptions(n)` | Max concurrent workflow resumptions | `10` |
| `WithMaxConcurrentTimers(n)` | Max concurrent timer handlers | `10` |
| `WithMaxConcurrentMessages(n)` | Max concurrent message handlers | `10` |

### Batch Sizes

Control how many items are processed per polling cycle.

```go
romancy.WithMaxWorkflowsPerBatch(50)   // At most 50 workflows per claim
romancy.WithMaxTimersPerBatch(200)     // More timers per cycle
romancy.WithMaxMessagesPerBatch(200)   // More messages per cycle
```

| Option | Description | Default |
|--------|-------------|---------|
| `WithMaxWorkflowsPerBatch(n)` | Most workflows one resumption claim takes (a claim never takes more than the free resumption slots) | `100` |
| `WithMaxTimersPerBatch(n)` | Timers per polling cycle | `100` |
| `WithMaxMessagesPerBatch(n)` | Channel messages per polling cycle | `100` |

## Background Task Intervals

Control how frequently background tasks run.

```go
app := romancy.NewApp(
	romancy.WithDatabase("postgres://..."),
	romancy.WithStaleLockInterval(30*time.Second),
	romancy.WithTimerCheckInterval(5*time.Second),
)
```

| Option | Description | Default |
|--------|-------------|---------|
| `WithStaleLockInterval(d)` | Stale lock cleanup frequency | `60s` |
| `WithStaleLockTimeout(d)` | Lease of a worker's lock on an instance (see below) | `5m` (300s) |
| `WithTimerCheckInterval(d)` | Timer expiry check | `10s` |
| `WithEventTimeoutInterval(d)` | Event timeout check | `30s` |
| `WithMessageCheckInterval(d)` | Channel message check | `5s` |
| `WithRecurCheckInterval(d)` | Recurred workflow check | `5s` |
| `WithChannelCleanupInterval(d)` | Channel message cleanup | `5m` (300s) |
| `WithChannelMessageRetention(d)` | Message retention period | `24h` |
| `WithWorkflowResumptionInterval(d)` | Workflow resumption frequency; also how long the instance of an aborted run waits before any worker claims it again | `1s` |
| `WithMaxWorkflowResumptionInterval(d)` | Ceiling of the resumption loop's idle backoff before jitter: while claims are empty, the wait doubles from the base interval up to `d` (a value below the base means the base), then up to 30% jitter is added. It also bounds how long an idle worker can take to pick up an instance whose lease expired after another worker crashed | unset: `min(32 × base, 60s)` |

The timer, message-timeout and recur intervals are backstops, not the usual delay of a wait:

- The leader's timer and message-timeout loops wake at the earliest pending deadline, or after their interval if that comes first. A run on the leader's process that suspends with a new deadline wakes the loop at once; a deadline registered by another worker is seen at the loop's next wake.
- When a run calls `Recur`, the worker that ran it makes the instance runnable at once, and its resumption loop starts the next iteration. The recur sweep only catches instances whose worker stopped first.
- SQLite and MySQL compare times to the second, so a wait can end up to about a second after its deadline there. Timers are rounded up, so a sleep never ends early.

`WithStaleLockTimeout` is the lease of a worker's lock on a workflow instance. A run renews its lease every fifth of it. When a worker crashes, the other workers take its instances over once the lease runs out, so a shorter lease recovers sooner and renews more often. A task claim older than the lease is reclaimed. Values under 5 seconds are raised to 5 seconds.

## Singleton Task Configuration

Control which background tasks run as singletons (only one worker executes at a time).

Singleton execution is automatic: workers elect a leader with the database, and only the leader runs these background tasks. There are no per-task singleton options in the current API; tune the election with the leader options below.

```go
app := romancy.NewApp(
	romancy.WithDatabase("postgres://..."),
	romancy.WithLeaderHeartbeatInterval(10*time.Second),
	romancy.WithLeaderLeaseDuration(30*time.Second),
)
```

## Leader Election

Configure leader election for coordinating singleton background tasks across multiple workers. Only the leader executes singleton tasks like stale lock cleanup and channel cleanup.

### WithLeaderHeartbeatInterval(duration)

Sets the interval at which the leader renews its lease.

```go
romancy.WithLeaderHeartbeatInterval(10 * time.Second)
```

**Default**: `15 seconds`

### WithLeaderLeaseDuration(duration)

Sets how long a leader holds its lease before it expires.

```go
romancy.WithLeaderLeaseDuration(30 * time.Second)
```

**Default**: `45 seconds`

**Important**: Should be at least 3x the heartbeat interval to allow for missed heartbeats.

| Option | Description | Default |
|--------|-------------|---------|
| `WithLeaderHeartbeatInterval(d)` | Leader lease renewal interval | `15s` |
| `WithLeaderLeaseDuration(d)` | Leader lease expiration time | `45s` |

## Capabilities

### WithCapabilityKey(key)

Derives capability secrets from a key, so issued tokens are never written to workflow history:

```go
app := romancy.NewApp(
    romancy.WithDatabase("postgres://..."),
    romancy.WithCapabilityKey([]byte(os.Getenv("CAPABILITY_KEY"))),
)
```

With a key, `IssueCapability` derives a capability's secret as `HMAC-SHA256(key, capabilityID)` and records only the capability's ID, kind and target; a replay derives the token again. Without a key, the token is recorded in the issuing workflow's history.

- Default: the bytes of the `DURAX_CAPABILITY_KEY` environment variable, if set; otherwise no key.
- Give every worker sharing the database the same key (Edda and Shikibu read the same variable).
- Do not change the key while instances that issued capabilities are running: their replays would derive different tokens.

## Observability

### WithHooks(hooks)

Sets workflow lifecycle hooks for observability. See [Lifecycle Hooks](../core-features/hooks.md) for details.

```go
import "github.com/i2y/romancy/hooks/otel"

app := romancy.NewApp(
	romancy.WithDatabase("postgres://..."),
	// Pass your tracer provider, or nil to use the global provider.
	romancy.WithHooks(otel.NewOTelHooks(nil)),
)
```

**Default**: No-op hooks

## Lifecycle

### WithShutdownTimeout(duration)

Sets the timeout for graceful shutdown. The deadline is this timeout or the context passed to `Shutdown`, whichever ends first. `Shutdown` works in this order:

1. It refuses new CloudEvents with 503, and this worker starts no new runs.
2. With a drain configured, it waits for the runs in progress, up to the drain timeout. An activity already running can finish and be recorded; a run that reaches new work stops there and leaves its instance `running` for a later run.
3. It cancels the background loops and the runs still in progress. A cancelled run hands its instance lock back and leaves the instance `running` for a later run.
4. It stops the outbox relayer and the PostgreSQL listener. The relayer hands back claimed outbox events it has not sent, making them `pending` again rather than leaving them `processing`.
5. It waits for the runs and loops and for accepted event work together. That event work keeps its own context while it finishes storing events and waking workflows, until it finishes or the deadline passes.
6. It releases the leader lock.

```go
romancy.WithShutdownTimeout(60 * time.Second)
```

If the deadline passes, `Shutdown` returns a timeout error and leaves storage open because goroutines may still be using it. Otherwise it closes storage.

**Default**: `30 * time.Second`

### WithShutdownDrainTimeout(duration)

Sets how long `Shutdown` lets the runs in progress finish before it cancels them. The default, zero, is no drain: runs are cancelled at once. Negative values mean zero.

During a drain an activity already in progress keeps its context, so it can finish its current unit of work and have its result recorded. The worker starts no new runs, and a run in progress stops before an activity or recorded step that its history does not answer. Such a run leaves its instance `running` and unlocked, ready for another worker. A run can still complete, fail, recur, or suspend into a durable wait during the drain. Activities can use `romancy.StopRequested(ctx)` to notice that the drain has begun; see [Activities and shutdown](../core-features/workflows-activities.md#activities-and-shutdown).

The drain is part of the shutdown deadline set by `WithShutdownTimeout` or by the context passed to `Shutdown`, not extra time after it. Make it shorter than that deadline, so runs cancelled when the drain ends still have time to hand their locks back.

```go
app := romancy.NewApp(
	romancy.WithDatabase("postgres://..."),
	romancy.WithShutdownTimeout(30*time.Second),
	romancy.WithShutdownDrainTimeout(20*time.Second),
)
```

**Default**: `0` (no drain)

## Complete Example

```go
package main

import (
    "context"
    "log"
    "time"

    "github.com/i2y/romancy"
    "github.com/i2y/romancy/hooks/otel"
)

func main() {
    enabled := true

    app := romancy.NewApp(
        // Database
        romancy.WithDatabase("postgres://user:password@localhost:5432/workflows"),

        // Worker identity
        romancy.WithWorkerID("worker-1"),
        romancy.WithServiceName("order-service"),

        // PostgreSQL optimizations
        romancy.WithListenNotify(&enabled),
        romancy.WithNotifyReconnectDelay(30 * time.Second),

        // Performance tuning
        romancy.WithMaxConcurrentResumptions(20),
        romancy.WithMaxWorkflowsPerBatch(200),
        romancy.WithTimerCheckInterval(5 * time.Second),

        // Outbox (if needed)
        romancy.WithOutbox(true),
        romancy.WithBrokerURL("http://broker/events"),

        // Observability
        romancy.WithHooks(otel.NewOTelHooks(nil)), // or pass your tracer provider

        // Lifecycle
        romancy.WithShutdownTimeout(60 * time.Second),
    )

    ctx := context.Background()
    if err := app.Start(ctx); err != nil {
        log.Fatal(err)
    }
    defer app.Shutdown(ctx)
}
```

## Database Migrations

Romancy **automatically applies database migrations** on startup. Migration files are embedded in the binary using Go's `embed` package, so no external files are needed at runtime.

### How It Works

1. **Automatic**: When `app.Start()` is called, Romancy checks for pending migrations
2. **dbmate-compatible**: Uses the same `schema_migrations` table and SQL format as [dbmate](https://github.com/amacneil/dbmate)
3. **Multi-worker safe**: Multiple pods/processes can start simultaneously without conflicts (uses UNIQUE constraint handling)
4. **Embedded**: Migration files are bundled into the binary

### Configuration

```go
// Default: auto-migration enabled
app := romancy.NewApp(
	romancy.WithDatabase("postgres://user:password@localhost/db"),
)
```

```go
// Disable auto-migration (manage manually with dbmate CLI)
app := romancy.NewApp(
	romancy.WithDatabase("postgres://user:password@localhost/db"),
	romancy.WithAutoMigrate(false),
)
```

### Cross-Framework Compatibility

The database schema is managed in the [durax-io/schema](https://github.com/durax-io/schema) repository, which is shared between:
- **Romancy** (Go)
- **Edda** (Python)

This ensures that both frameworks can work with the same database.

### Manual Migration with dbmate (Optional)

If you prefer to manage migrations externally (e.g., in CI/CD pipelines), disable auto-migration and use the dbmate CLI:

```bash
# Install dbmate
brew install dbmate  # macOS
# or: go install github.com/amacneil/dbmate@latest

# Run migrations
dbmate --url "sqlite:workflow.db" --migrations-dir schema/db/migrations/sqlite up
dbmate --url "postgres://user:password@localhost/db?sslmode=disable" --migrations-dir schema/db/migrations/postgresql up
dbmate --url "mysql://user:password@localhost/db" --migrations-dir schema/db/migrations/mysql up
```

### Migration Commands (dbmate)

| Command | Description |
|---------|-------------|
| `dbmate up` | Run all pending migrations |
| `dbmate down` | Rollback the last migration |
| `dbmate status` | Show migration status |
| `dbmate create NAME` | Create a new migration file |

### Schema Submodule (For Romancy Contributors)

!!! info
    **Regular users can skip this section.** Migration files are embedded in the romancy binary, so submodule setup is not required.

Only needed if you are contributing to romancy itself and need to modify the database schema:

```bash
git submodule add https://github.com/durax-io/schema.git schema
git submodule update --init --recursive
```
