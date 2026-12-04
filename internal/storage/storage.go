package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrWorkflowNotCancellable indicates that the workflow cannot be cancelled.
// This happens when the workflow is already completed, cancelled, failed, or does not exist.
var ErrWorkflowNotCancellable = errors.New("workflow cannot be cancelled")

// likeEscape escapes LIKE wildcards (plus the backslash escape char) so a
// caller-supplied prefix is matched literally under ESCAPE '\'.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func likeEscape(s string) string { return likeEscaper.Replace(s) }

// ErrInstanceAlreadyExists indicates that CreateInstance found an instance
// with the same ID. Callers can use it for idempotent starts: starting the
// same instance ID twice results in a single instance.
var ErrInstanceAlreadyExists = errors.New("workflow instance already exists")

// ErrLockNotHeld is returned by the IfLocked operations and by RefreshLock
// when the worker no longer holds the instance's lock (it expired and another
// worker acquired it, or it was released). Writes guarded by it are fencing
// checks: they are refused instead of being applied over a lost lock.
var ErrLockNotHeld = errors.New("workflow instance lock is not held by this worker")

// ErrInstanceTerminated is returned by UpdateInstanceStatusIfLocked when the
// instance already reached a terminal status (completed, failed, cancelled).
// Terminal statuses are absorbing: a cancel that landed while a run held the
// lock, or a timer that fires after the cancel, must not bring it back.
var ErrInstanceTerminated = errors.New("workflow instance already terminated")

// ChannelClaimStaleSeconds bounds how long a competing-mode message claim may
// stay unconsumed before another instance may take it over. A claim normally
// lives only for the window between claiming and the workflow recording the
// receive result, so a claim older than this implies its owner died
// mid-consume. Aligned with the workflow lock lease duration.
const ChannelClaimStaleSeconds = 300

// NewLockIdentity returns a fresh lock-holder identity for one claim epoch
// ("workerID#epoch"). Store it in place of the plain workerID everywhere a
// lock operation expects a holder: every fenced write (`...IfLocked`) checks
// `locked_by = holder`, so a stale write issued after the instance was
// re-claimed under a newer epoch is rejected — even when the new holder is
// the same worker process (e.g. a run that lost its lease, or a restarted
// worker reusing the same workerID).
func NewLockIdentity(workerID string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s#%x", workerID, b[:])
}

// lockIdentityLength is the length in characters of a holder identity for
// workerID: the worker ID, '#', and the 16 hexadecimal digits NewLockIdentity
// adds.
func lockIdentityLength(workerID string) int {
	return utf8.RuneCountInString(workerID) + 17
}

// lockIdentityMatch renders the exact prefix and character lengths a holder
// identity of workerID must have. Lengths are characters, not bytes: a worker
// ID is text.
func lockIdentityMatch(workerID string) (prefix string, prefixChars, holderChars int) {
	prefix = workerID + "#"
	return prefix, utf8.RuneCountInString(prefix), lockIdentityLength(workerID)
}

// Executor is a database executor interface that can be either *sql.DB or *sql.Tx.
// This allows users to execute custom SQL queries within the same transaction
// as the workflow activity.
type Executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Storage defines the interface for workflow persistence.
// Implementations must be safe for concurrent use.
type Storage interface {
	// Initialize sets up the storage (create tables, etc.)
	Initialize(ctx context.Context) error

	// Close closes the storage connection
	Close() error

	// DB returns the underlying database connection.
	// This is primarily used for migrations.
	DB() *sql.DB

	// Transaction Management
	TransactionManager

	// Workflow Instance Operations
	InstanceManager

	// Locking Operations
	LockManager

	// History Operations
	HistoryManager

	// Timer Subscription Operations
	TimerSubscriptionManager

	// Outbox Operations
	OutboxManager

	// Compensation Operations
	CompensationManager

	// Channel Operations
	ChannelManager

	// Group Operations
	GroupManager

	// Actor Registry/Monitor Operations
	ActorRegistryManager

	// Capability Operations
	CapabilityManager

	BlobStore

	FileStore

	TaskStore

	// System Lock Operations
	SystemLockManager

	// History Archive Operations
	HistoryArchiveManager
}

// TransactionManager handles transaction operations.
type TransactionManager interface {
	// BeginTransaction starts a new transaction.
	// Returns a context with the transaction attached.
	BeginTransaction(ctx context.Context) (context.Context, error)

	// CommitTransaction commits the current transaction.
	CommitTransaction(ctx context.Context) error

	// RollbackTransaction rolls back the current transaction.
	RollbackTransaction(ctx context.Context) error

	// InTransaction returns true if there is an active transaction.
	InTransaction(ctx context.Context) bool

	// Conn returns the database executor for the current context.
	// If a transaction is active, returns the transaction; otherwise, returns the database.
	// This allows users to execute custom SQL queries within the same transaction.
	Conn(ctx context.Context) Executor

	// RegisterPostCommitCallback registers a callback to be executed after a successful commit.
	// This is used for operations that should only happen if the transaction commits,
	// such as notifying waiting subscribers after a message is published.
	// Returns an error if not currently in a transaction.
	RegisterPostCommitCallback(ctx context.Context, cb func() error) error
}

// InstanceManager handles workflow instance CRUD operations.
type InstanceManager interface {
	// CreateInstance creates a new workflow instance.
	CreateInstance(ctx context.Context, instance *WorkflowInstance) error

	// GetInstance retrieves a workflow instance by ID.
	GetInstance(ctx context.Context, instanceID string) (*WorkflowInstance, error)

	// UpdateInstanceStatus updates the status and related fields.
	UpdateInstanceStatus(ctx context.Context, instanceID string, status WorkflowStatus, errorMsg string) error

	// UpdateInstanceStatusIfLocked is UpdateInstanceStatus with a fencing
	// check: the update is applied only while workerID holds the instance's
	// lock, and ErrLockNotHeld is returned otherwise.
	UpdateInstanceStatusIfLocked(ctx context.Context, instanceID string, status WorkflowStatus, errorMsg string, workerID string) error

	// UpdateInstanceActivity updates the current activity ID.
	UpdateInstanceActivity(ctx context.Context, instanceID string, activityID string) error

	// UpdateInstanceOutput updates the output data for a completed workflow.
	UpdateInstanceOutput(ctx context.Context, instanceID string, outputData []byte) error

	// UpdateInstanceOutputIfLocked is UpdateInstanceOutput with a fencing
	// check on workerID, as UpdateInstanceStatusIfLocked.
	UpdateInstanceOutputIfLocked(ctx context.Context, instanceID string, outputData []byte, workerID string) error

	// UpdateInstanceInputIfLocked replaces the instance's input data —
	// used by Recur, whose next iteration must run with the new input
	// rather than the original. Fenced on workerID as above.
	UpdateInstanceInputIfLocked(ctx context.Context, instanceID string, inputData []byte, workerID string) error

	// CancelInstance marks a workflow as cancelled.
	CancelInstance(ctx context.Context, instanceID string, reason string) error

	// ListInstances lists workflow instances with optional filtering and pagination.
	// Returns PaginationResult with cursor-based pagination.
	ListInstances(ctx context.Context, opts ListInstancesOptions) (*PaginationResult, error)

	// FindResumableWorkflows finds workflows that are ready to be resumed.
	// Returns workflows with status='running' that don't have an active lock.
	// These are typically workflows that had a message delivered and are waiting
	// for a worker to pick them up and resume execution.
	// workflowNames narrows the result to the named workflows: a worker asks
	// for only the workflows it can run, so that instances of other workflows
	// are left for other workers. nil (or empty) matches every workflow.
	// limit specifies the maximum number of workflows to return (0 = default 100).
	FindResumableWorkflows(ctx context.Context, workflowNames []string, limit int) ([]*ResumableWorkflow, error)
}

// ListInstancesOptions defines options for listing instances.
type ListInstancesOptions struct {
	// Pagination
	Limit     int    // Page size (default: 50)
	PageToken string // Cursor token for pagination (format: "ISO_DATETIME||INSTANCE_ID")

	// Filters
	StatusFilter       WorkflowStatus // Filter by status
	WorkflowNameFilter string         // Filter by workflow name (partial match, case-insensitive)
	InstanceIDFilter   string         // Filter by instance ID (partial match, case-insensitive)
	StartedAfter       *time.Time     // Filter instances started after this time
	StartedBefore      *time.Time     // Filter instances started before this time
	InputFilters       map[string]any // Filter by JSON paths in input data (exact match)

	// Deprecated: Use StatusFilter instead
	Status WorkflowStatus
	// Deprecated: Use WorkflowNameFilter instead
	WorkflowName string
	// Deprecated: Use PageToken instead
	Offset int
}

// LockManager handles distributed locking operations.
type LockManager interface {
	// TryAcquireLock attempts to acquire a lock on a workflow instance.
	// Returns true if the lock was acquired, false if already locked.
	TryAcquireLock(ctx context.Context, instanceID, workerID string, timeoutSec int) (bool, error)

	// ReleaseLock releases the lock on a workflow instance.
	ReleaseLock(ctx context.Context, instanceID, workerID string) error

	// ReleaseLocksOfWorker releases the locks held under any identity that
	// NewLockIdentity(workerID) makes: the instance locks of this runtime's
	// instances, and the named system locks. It answers the number of
	// instance locks released. The worker ID is matched exactly, also on
	// MySQL, whose default collation ignores case.
	ReleaseLocksOfWorker(ctx context.Context, workerID string, systemLocks ...string) (int64, error)

	// RefreshLock extends the lock timeout. It answers ErrLockNotHeld when the
	// worker no longer holds the lock.
	RefreshLock(ctx context.Context, instanceID, workerID string, timeoutSec int) error

	// CleanupStaleLocks releases locks that have expired and returns
	// information about running workflows that need to be resumed.
	CleanupStaleLocks(ctx context.Context, timeoutSec int) ([]StaleWorkflowInfo, error)

	// ClaimResumableWorkflows atomically claims up to limit resumable
	// instances for workerID: one statement both selects claimable rows
	// (running, of a workflow version this worker runs, unlocked or
	// lease-expired) and installs the lease, so concurrent workers take
	// disjoint sets instead of all racing to claim the same head rows that
	// FindResumableWorkflows returns. Instances of another source hash are
	// left for the workers that run that code. An empty versions claims
	// nothing.
	ClaimResumableWorkflows(ctx context.Context, workerID string, versions []WorkflowVersion, leaseSec, limit int) ([]*ResumableWorkflow, error)
}

// HistoryManager handles workflow execution history.
type HistoryManager interface {
	// AppendHistory adds a new history event.
	AppendHistory(ctx context.Context, event *HistoryEvent) error

	// AppendHistoryIfLocked is AppendHistory with a fencing check: the event
	// is appended only while workerID holds the instance's lock, and
	// ErrLockNotHeld is returned otherwise. A duplicate (instance_id,
	// activity_id) is a no-op as it is for AppendHistory.
	AppendHistoryIfLocked(ctx context.Context, event *HistoryEvent, workerID string) error

	// GetHistoryPaginated retrieves history events for an instance with pagination.
	// Returns events with id > afterID, up to limit events.
	// Returns (events, hasMore, error).
	GetHistoryPaginated(ctx context.Context, instanceID string, afterID int64, limit int) ([]*HistoryEvent, bool, error)

	// GetHistoryCount returns the total number of history events for an instance.
	GetHistoryCount(ctx context.Context, instanceID string) (int64, error)

	// GetHistoryStats counts the live (not archived) history rows of an
	// instance and sums the byte lengths of event_data and event_data_binary,
	// counting NULL as 0. Inside a transaction it reads through that
	// transaction.
	GetHistoryStats(ctx context.Context, instanceID string) (events int, bytes int64, err error)
}

// TimerSubscriptionManager handles timer subscriptions.
type TimerSubscriptionManager interface {
	// RegisterTimerSubscription registers a workflow to wait for a timer.
	RegisterTimerSubscription(ctx context.Context, sub *TimerSubscription) error

	// FindExpiredTimers finds timers that have expired.
	// limit specifies the maximum number of timers to return (0 = default 100).
	FindExpiredTimers(ctx context.Context, limit int) ([]*TimerSubscription, error)

	// NextTimerExpiry returns the earliest expiry of the timers FindExpiredTimers
	// returns once they are due, without the due-time condition. ok is false when
	// no such timer exists. The time is in UTC.
	NextTimerExpiry(ctx context.Context) (at time.Time, ok bool, err error)

	// RemoveTimerSubscription removes a timer subscription.
	RemoveTimerSubscription(ctx context.Context, instanceID, timerID string) error

	// RemoveTimerSubscriptionByID removes a timer subscription by primary key.
	// It reports whether a row was deleted.
	RemoveTimerSubscriptionByID(ctx context.Context, id int64) (bool, error)
}

// OutboxManager handles the transactional outbox.
type OutboxManager interface {
	// AddOutboxEvent adds an event to the outbox.
	AddOutboxEvent(ctx context.Context, event *OutboxEvent) error

	// GetPendingOutboxEvents retrieves pending events for sending.
	// Peek only: concurrent relayers must use ClaimOutboxEvents, which moves
	// the rows to 'processing' atomically.
	GetPendingOutboxEvents(ctx context.Context, limit int) ([]*OutboxEvent, error)

	// ClaimOutboxEvents atomically moves up to limit events to 'processing'
	// and returns them, so concurrent relayers take disjoint batches. It
	// claims 'pending' events and 'processing' events whose claim is older
	// than staleBefore (a crashed relayer's leftovers: at-least-once delivery
	// already tolerates the resulting rare duplicate). For 'processing' rows
	// published_at holds the claim time.
	ClaimOutboxEvents(ctx context.Context, staleBefore time.Time, limit int) ([]*OutboxEvent, error)

	// ReleaseOutboxEvent returns a claimed ('processing') event to 'pending'
	// for a later attempt, e.g. after a transient send failure.
	ReleaseOutboxEvent(ctx context.Context, eventID string) error

	// MarkOutboxEventSent marks an event as successfully sent.
	MarkOutboxEventSent(ctx context.Context, eventID string) error

	// MarkOutboxEventFailed marks an event as failed to send.
	MarkOutboxEventFailed(ctx context.Context, eventID string) error

	// IncrementOutboxAttempts increments the attempt count for an event.
	IncrementOutboxAttempts(ctx context.Context, eventID string) error

	// CleanupOldOutboxEvents removes old sent events.
	CleanupOldOutboxEvents(ctx context.Context, olderThan time.Duration) error
}

// CompensationManager handles saga compensation.
type CompensationManager interface {
	// AddCompensation registers a compensation action.
	AddCompensation(ctx context.Context, entry *CompensationEntry) error

	// GetCompensations retrieves compensation entries in LIFO order (by created_at DESC).
	// Status tracking is done via history events (CompensationExecuted, CompensationFailed).
	GetCompensations(ctx context.Context, instanceID string) ([]*CompensationEntry, error)

	// ClearCompensations removes every compensation registered for the
	// instance. A recur ends the iteration they belong to: a failure in a
	// later iteration must not undo an earlier, finished one.
	ClearCompensations(ctx context.Context, instanceID string) error
}

// ========================================
// Channel Manager
// ========================================

// ChannelManager handles channel-based messaging operations.
type ChannelManager interface {
	// PublishToChannel publishes a message to a channel.
	// For direct messages, use dynamic channel names (e.g., "channel:instance_id").
	//
	// The insert takes the channel's insert lock and holds it until its
	// transaction ends, so the ids of one channel commit in id order
	// (SEMANTICS §3, channel_lock.go). Inside a transaction, other publishers
	// to the channel wait for its commit; outside one, the publish runs in a
	// short transaction of its own.
	PublishToChannel(ctx context.Context, channelName string, dataJSON []byte, metadata []byte) (int64, error)

	// PublishBinaryToChannel publishes a message whose data is bytes: a
	// binary message (data_type 'binary', the bytes in data_binary), which
	// every runtime receives as its byte type (SEMANTICS §3). It takes the
	// channel's insert lock as PublishToChannel does.
	PublishBinaryToChannel(ctx context.Context, channelName string, data []byte, metadata []byte) (int64, error)

	// SubscribeToChannel subscribes an instance to a channel. A broadcast
	// subscription receives the messages published after it, except on the
	// instance's own direct channel "{channel}:{instanceID}": that channel is
	// a mailbox, and its subscription also receives the messages sent before.
	SubscribeToChannel(ctx context.Context, instanceID, channelName string, mode ChannelMode) error

	// UnsubscribeFromChannel unsubscribes an instance from a channel.
	UnsubscribeFromChannel(ctx context.Context, instanceID, channelName string) error

	// GetChannelSubscription retrieves a subscription for an instance and channel.
	GetChannelSubscription(ctx context.Context, instanceID, channelName string) (*ChannelSubscription, error)

	// GetChannelMode retrieves the mode for a channel (from any existing subscription).
	// Returns empty string if no subscriptions exist.
	GetChannelMode(ctx context.Context, channelName string) (ChannelMode, error)

	// RegisterChannelReceiveAndReleaseLock atomically registers a channel receive wait
	// and releases the workflow lock, in a single transaction. It re-checks pending
	// messages inside that transaction: a message committed between the caller's
	// earlier pending check and this call must not leave the instance waiting
	// forever. When a pending message exists it does not register the wait; it
	// only releases the lock with the instance still 'running' so a resumption
	// drains the message, and returns registered=false.
	//
	// alsoChannels are further channels that the same receive reads (WaitEvent
	// reads the event type and the instance's own direct channel, where
	// targeted events are stored). A message pending on any of them keeps the
	// instance running. The wait is registered on each of them, its timeout
	// only on channelName, so a delivery on any channel ends the wait.
	RegisterChannelReceiveAndReleaseLock(
		ctx context.Context,
		instanceID, channelName, workerID, activityID string,
		timeoutAt *time.Time,
		alsoChannels ...string,
	) (registered bool, err error)

	// RequeueChannelWaitsWithPending flips instances back to 'running' when they
	// are waiting for a channel message that has already arrived. This is the
	// backstop for the publish/registration race the registration transaction
	// cannot cover (a publisher's waiter scan that ran between the pending check
	// and the commit): it bounds the wakeup delay to one sweep interval and also
	// heals waits stranded by notification loss. Returns the number requeued.
	RequeueChannelWaitsWithPending(ctx context.Context) (int, error)

	// GetPendingChannelMessages retrieves pending messages for a channel after a given ID.
	GetPendingChannelMessages(ctx context.Context, channelName string, afterID int64, limit int) ([]*ChannelMessage, error)

	// GetPendingChannelMessagesForInstance gets pending messages for a specific subscriber.
	// For broadcast mode: Returns messages with id > cursor (messages not yet seen by this instance)
	// For competing mode: Returns unclaimed messages (not yet claimed by any instance)
	GetPendingChannelMessagesForInstance(ctx context.Context, instanceID, channelName string) ([]*ChannelMessage, error)

	// ClaimChannelMessage claims a channel_messages row (identified by its
	// numeric id) for competing mode. The claim is keyed on the row's
	// message_id UUID, matching channel_message_claims's foreign key. It is
	// idempotent for the same instance and allows takeover of claims whose
	// owner is in a terminal status or whose claimed_at is older than
	// ChannelClaimStaleSeconds (crash between claim and history record).
	// Returns false only when another live instance holds a fresh claim.
	ClaimChannelMessage(ctx context.Context, messageID int64, instanceID string) (bool, error)

	// DeleteChannelMessage deletes a message from the channel.
	DeleteChannelMessage(ctx context.Context, messageID int64) error

	// UpdateDeliveryCursor updates the delivery cursor for broadcast mode.
	UpdateDeliveryCursor(ctx context.Context, instanceID, channelName string, lastMessageID int64) error

	// GetDeliveryCursor gets the current delivery cursor for an instance and channel.
	GetDeliveryCursor(ctx context.Context, instanceID, channelName string) (int64, error)

	// GetChannelSubscribersWaiting finds subscribers waiting for messages on a channel.
	GetChannelSubscribersWaiting(ctx context.Context, channelName string) ([]*ChannelSubscription, error)

	// ClearChannelWaitingState ends the wait registered on an instance's
	// subscription to channelName. A wait can be registered on several of the
	// instance's subscriptions (RegisterChannelReceiveAndReleaseLock's
	// alsoChannels); it is cleared on all of them.
	ClearChannelWaitingState(ctx context.Context, instanceID, channelName string) error

	// DeliverChannelMessage delivers a message to a waiting subscriber (records in history).
	DeliverChannelMessage(ctx context.Context, instanceID string, message *ChannelMessage) error

	// DeliverChannelMessageWithLock delivers a message to instanceID while it
	// waits on channelName, using the Lock-First pattern. This is used for
	// load balancing in multi-worker environments:
	// 1. Try to acquire lock on the target instance
	// 2. If lock fails, return (nil, nil) - another worker will handle it
	// 3. Pick the oldest message the instance may receive now on the
	//    channels its wait is on (a WaitEvent waits on two): the first
	//    after its cursor (broadcast, direct), or the first it can claim
	//    (competing)
	// 4. Record that message in history
	// 5. Update status to 'running'
	// 6. Release lock
	// trigger is the message whose publish prompted the delivery, or nil when
	// the wake is for the channel as a whole. It is not necessarily the one
	// delivered: the wakes of two publishes run in either order, and delivering
	// the later message first would move the cursor past the earlier one.
	// Returns the delivery info if successful,
	// nil if the lock was not acquired, the instance does not wait on
	// channelName, or there is nothing to deliver.
	DeliverChannelMessageWithLock(
		ctx context.Context,
		instanceID string,
		channelName string,
		trigger *ChannelMessage,
		workerID string,
		lockTimeoutSec int,
	) (*ChannelDeliveryResult, error)

	// CleanupOldChannelMessages removes old channel messages.
	CleanupOldChannelMessages(ctx context.Context, olderThan time.Duration) error

	// FindExpiredChannelSubscriptions finds channel subscriptions that have timed out.
	// limit specifies the maximum number of subscriptions to return (0 = default 100).
	FindExpiredChannelSubscriptions(ctx context.Context, limit int) ([]*ChannelSubscription, error)

	// NextChannelTimeout returns the earliest timeout of the registered channel
	// waits FindExpiredChannelSubscriptions returns once they are due, without
	// the due-time condition. ok is false when no such wait exists. The time is
	// in UTC.
	NextChannelTimeout(ctx context.Context) (at time.Time, ok bool, err error)
}

// ========================================
// Group Manager
// ========================================

// GroupManager handles Erlang pg-style group membership operations.
type GroupManager interface {
	// JoinGroup adds an instance to a group.
	JoinGroup(ctx context.Context, instanceID, groupName string) error

	// LeaveGroup removes an instance from a group.
	LeaveGroup(ctx context.Context, instanceID, groupName string) error

	// GetGroupMembers retrieves all instance IDs in a group.
	GetGroupMembers(ctx context.Context, groupName string) ([]string, error)

	// LeaveAllGroups removes an instance from all groups.
	LeaveAllGroups(ctx context.Context, instanceID string) error
}

// ========================================
// Actor Registry Manager
// ========================================

// ActorRegistryManager provides Erlang-style actor naming and monitoring:
// register/whereis for name lookup, and monitor/emit-down for termination
// notification (Erlang 'DOWN' messages delivered over a channel).
type ActorRegistryManager interface {
	// RegisterActorName binds a unique name to an instance. Returns an error
	// if the name is already taken by a different (live) instance.
	RegisterActorName(ctx context.Context, name, instanceID, framework string) error

	// UnregisterActorName removes a name binding (idempotent).
	UnregisterActorName(ctx context.Context, name string) error

	// UnregisterOwnActorName removes the binding of name only when owner
	// holds it: a name bound to another instance is ErrNotOwner, an unbound
	// name a no-op. Workflow code unregisters through this form.
	UnregisterOwnActorName(ctx context.Context, name, owner string) error

	// WhereisActor resolves a name to an instance ID. Returns "" if unbound.
	WhereisActor(ctx context.Context, name string) (string, error)

	// MonitorActor registers that watcherInstanceID be notified on channel
	// (typically its direct channel, "channel:{watcher}") when targetInstanceID
	// reaches a terminal status. Idempotent per (watcher, target).
	MonitorActor(ctx context.Context, watcherInstanceID, targetInstanceID, channel string) error

	// UnmonitorActor removes a monitor registration (idempotent).
	UnmonitorActor(ctx context.Context, watcherInstanceID, targetInstanceID string) error

	// EmitActorDownForTerminated publishes a DOWN message to each monitor's
	// channel for every target already in a terminal status. The transaction
	// that publishes a DOWN also removes its monitor row and the target's
	// actor_names bindings (up to 100 monitors per transaction, oldest
	// first); the bindings of terminated instances nobody monitored are
	// removed after. It is safe to run repeatedly, and overlapping (leader
	// sweep). Returns the number of DOWN notifications emitted.
	EmitActorDownForTerminated(ctx context.Context) (int, error)

	// EmitActorDownForTarget does the sweep's work for the monitors of one
	// target, only when that target is terminal, and answers the DOWN
	// messages it published. It shares the sweep's consume-before-publish
	// rule, so overlapping emission never sends a monitor's DOWN twice.
	EmitActorDownForTarget(ctx context.Context, targetInstanceID string) ([]*ChannelMessage, error)

	// ListLinkedTargets lists the monitors of linked children whose watcher
	// is terminal and whose target is still cancellable, oldest first. An
	// empty watcherInstanceID means every watcher.
	ListLinkedTargets(ctx context.Context, watcherInstanceID string, limit int) ([]MonitorLink, error)
}

// ========================================
// Capability Manager
// ========================================

// Capability kinds for the actor permission model.
const (
	CapabilityKindActor      = "actor"       // operate on an actor (send/cancel/inspect)
	CapabilityKindChannelPub = "channel_pub" // publish to a channel
	CapabilityKindChannelSub = "channel_sub" // receive/drain a channel
	CapabilityKindFSWrite    = "fs_write"    // write to a shared-FS path
)

// ActorCapability is a stored capability grant. Only the secret's hash is
// persisted — the plaintext secret leaves the system in the issued token.
type ActorCapability struct {
	ID         string
	Kind       string
	Target     string
	SecretHash string
	GrantedBy  string
	ExpiresAt  *time.Time
}

// CapabilityManager manages capability grants: issue (store hash), check
// (hash+expiry lookup), and revoke.
type CapabilityManager interface {
	// GrantCapability stores a capability grant.
	GrantCapability(ctx context.Context, cap *ActorCapability) error

	// RevokeCapability removes a grant by its capability ID (idempotent).
	RevokeCapability(ctx context.Context, capabilityID string) error

	// RevokeOwnCapability removes a grant only when owner issued it
	// (granted_by): another instance's grant is ErrNotOwner, an unknown ID a
	// no-op. Workflow code revokes through this form.
	RevokeOwnCapability(ctx context.Context, capabilityID, owner string) error

	// HasCapabilityGrants reports whether ANY grant exists for (kind, target).
	// Channels with at least one grant are "sealed": the corresponding
	// operation then requires a valid capability token.
	HasCapabilityGrants(ctx context.Context, kind, target string) (bool, error)
	// CheckCapability verifies a presented secret for (kind, target) against
	// the stored hash and expiry. Returns false for unknown/expired grants.
	CheckCapability(ctx context.Context, kind, target, secretHash string) (bool, error)

	// DeleteExpiredCapabilities removes expired grants, keeping the newest
	// grant of each (kind, target) unless an unexpired one remains: a
	// channel stays sealed while any grant row exists, so expiry must never
	// delete the last one and unseal it (SEMANTICS §3a). "Newest" orders by
	// created_at, then id. Returns the number of rows deleted (leader sweep).
	DeleteExpiredCapabilities(ctx context.Context) (int64, error)
}

// BlobStore is a content-addressed store for large payloads. The key is
// the content hash (e.g. sha256 hex); writes are idempotent.
type BlobStore interface {
	// PutBlob stores data under its content hash (idempotent).
	PutBlob(ctx context.Context, hash string, data []byte, createdBy string) error

	// GetBlob returns the data stored under hash, or nil if absent.
	GetBlob(ctx context.Context, hash string) ([]byte, error)

	// GetBlobInfo returns size/creator metadata for hash, or nil if absent.
	GetBlobInfo(ctx context.Context, hash string) (*BlobInfo, error)
}

// BlobInfo describes a stored blob without its payload.
type BlobInfo struct {
	Hash      string
	SizeBytes int64
	CreatedBy string
	// CreatedAt is normalized to RFC3339 when the driver returns a time;
	// string-serialized timestamps are passed through as stored.
	CreatedAt string
}

// FSObject is a versioned file in the shared actor filesystem.
type FSObject struct {
	Path    string
	Owner   string
	Data    []byte
	Version int64
}

// expiryParam serializes an optional expiry for storage: canonical UTC
// string when set, nil otherwise.
func expiryParam(exp *time.Time) any {
	if exp == nil {
		return nil
	}
	return canonicalTS(*exp)
}

// utcTimePtr returns t in UTC (nil stays nil). PostgreSQL TIMESTAMP and
// MySQL DATETIME columns keep a wall clock, so times are written in UTC.
func utcTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

// canonicalTS renders a timestamp as a fixed-width UTC string
// ("2006-01-02 15:04:05") that is lexically comparable across sqlite TEXT,
// postgres TIMESTAMP, and mysql DATETIME columns.
// RoundUpDeadline rounds a timer deadline up to a whole second before it is
// stored. SQLite keeps timestamps as text to the second and MySQL in
// TIMESTAMP(0) columns, and an expired timer is one whose deadline is <=
// now, so a deadline with a fraction would fire up to a second early there
// (truncated, or rounded to the nearest second); rounded up, it fires at
// the earliest at the requested instant. Receive timeouts need no rounding:
// they expire only once the stored deadline is < now.
func RoundUpDeadline(t time.Time) time.Time {
	if whole := t.Truncate(time.Second); !whole.Equal(t) {
		return whole.Add(time.Second)
	}
	return t
}

func canonicalTS(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

// canonicalTSFrom normalizes a driver-returned expires_at value (time.Time,
// string, or []byte) to the canonical comparable form.
func canonicalTSFrom(v any) string {
	switch x := v.(type) {
	case time.Time:
		return canonicalTS(x)
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

// ErrFSConflict is returned by FS writes when the expected version does
// not match the stored version (optimistic concurrency).
var ErrFSConflict = errors.New("actor_fs: version conflict")

// FileStore is the shared actor filesystem. Writes are CAS on version:
// expectedVersion 0 means "create (must not exist)"; >0 means update only
// if the stored version matches.
type FileStore interface {
	// FSGet returns the object at path, or nil if absent.
	FSGet(ctx context.Context, path string) (*FSObject, error)

	// FSPut writes data at path with CAS on version.
	// expectedVersion 0 = create; ErrFSConflict if path already exists.
	// expectedVersion >0 = update; ErrFSConflict if stored version differs.
	FSPut(ctx context.Context, path string, data []byte, owner string, expectedVersion int64) error

	// FSDelete removes path only when expectedVersion matches (0 = unconditional).
	FSDelete(ctx context.Context, path string, expectedVersion int64) error

	// FSList returns objects whose path starts with prefix, ordered by
	// path. Listing is metadata-only — Data is left nil.
	FSList(ctx context.Context, prefix string) ([]*FSObject, error)

	// FSListData is FSList with each object's Data.
	FSListData(ctx context.Context, prefix string) ([]*FSObject, error)
}

// ActorTask is a claimable unit of work posted to a channel (Vercel
// Board-style task primitive over competing channels).
type ActorTask struct {
	ID        string
	Channel   string
	Data      []byte
	State     string // "open" | "claimed" | "done" | "failed"
	ClaimedBy string
	Result    []byte
	Attempts  int
}

// ErrTaskConflict is returned when a task state transition loses the race
// (already claimed / completed by someone else).
var ErrTaskConflict = errors.New("actor_tasks: state conflict")

// ErrTaskNotFound is returned when a task ID does not exist.
var ErrTaskNotFound = errors.New("actor_tasks: not found")

// TaskStore manages the durable task queue.
type TaskStore interface {
	// PostTask inserts a new open task and publishes a "task_posted"
	// notice on the channel's task-event stream (channel + ":tasks").
	PostTask(ctx context.Context, task *ActorTask) error

	// GetTask returns the task by ID, or nil, nil when absent.
	GetTask(ctx context.Context, taskID string) (*ActorTask, error)

	// ClaimTask atomically claims the oldest open task on channel for
	// claimant. Returns nil, nil when no open task exists.
	ClaimTask(ctx context.Context, channel, claimant string) (*ActorTask, error)

	// CompleteTask marks a claimed task done or failed (CAS on claimant).
	CompleteTask(ctx context.Context, taskID, claimant string, result []byte, failed bool) error

	// ListTasks returns tasks on channel filtered by state ("" = all).
	ListTasks(ctx context.Context, channel, state string) ([]*ActorTask, error)

	// ChannelMessagesSince returns messages on channel published after
	// the given message_id cursor (empty = all, ordered by insertion id).
	// A cursor that names no message on channel (consumed, cleaned up, or
	// never published there) is ErrCursorNotFound: reading on from it would
	// silently start over at the beginning.
	ChannelMessagesSince(ctx context.Context, channel, messageID string) ([]*ChannelMessage, error)

	// ChannelMessagesAfter returns messages on channel whose row id is
	// larger than afterID, ordered by id (0 = all). Unlike a message_id
	// cursor it keeps working after the cursor message is deleted.
	ChannelMessagesAfter(ctx context.Context, channel string, afterID int64) ([]*ChannelMessage, error)

	// ReclaimStaleTasks returns claimed tasks whose claim is older than
	// maxAge back to 'open' (orphan recovery — a crashed claimant's task
	// becomes claimable again). Returns the number reclaimed.
	ReclaimStaleTasks(ctx context.Context, maxAge time.Duration) (int64, error)
}

// ========================================
// System Lock Manager
// ========================================

// SystemLockManager handles system-level locks for background tasks.
type SystemLockManager interface {
	// TryAcquireSystemLock attempts to acquire a system lock.
	// Returns true if the lock was acquired.
	TryAcquireSystemLock(ctx context.Context, lockName, workerID string, timeoutSec int) (bool, error)

	// ReleaseSystemLock releases a system lock.
	ReleaseSystemLock(ctx context.Context, lockName, workerID string) error

	// CleanupExpiredSystemLocks removes expired system locks.
	CleanupExpiredSystemLocks(ctx context.Context) error
}

// ========================================
// History Archive Manager
// ========================================

// HistoryArchiveManager handles history archival for the recur pattern.
type HistoryArchiveManager interface {
	// ArchiveHistory moves all history events for an instance to the archive table.
	ArchiveHistory(ctx context.Context, instanceID string) error

	// GetArchivedHistory retrieves archived history events for an instance.
	GetArchivedHistory(ctx context.Context, instanceID string) ([]*ArchivedHistoryEvent, error)

	// CleanupInstanceSubscriptions removes all subscriptions for an instance.
	// This is used during recur to clean up stale subscriptions.
	CleanupInstanceSubscriptions(ctx context.Context, instanceID string) error
}
