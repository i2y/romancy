// Package storage provides the storage layer for Romancy.
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/i2y/romancy/internal/notify"
)

// PostgresStorage implements the Storage interface using PostgreSQL.
type PostgresStorage struct {
	db            *sql.DB
	driver        Driver
	notifyEnabled bool
}

// NewPostgresStorage creates a new PostgreSQL storage.
// The connStr should be a PostgreSQL connection string:
// "postgres://user:password@localhost:5432/dbname?sslmode=disable"
func NewPostgresStorage(connStr string) (*PostgresStorage, error) {
	config, err := pgx.ParseConfig(connStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse connection string: %w", err)
	}
	// The schema's timestamps are TIMESTAMP (without time zone): NOW() is
	// converted to the session time zone, and pgx stores a time.Time's wall
	// clock as is. Both sides agree only on UTC — writes from Go are UTC —
	// so the session is pinned to it unless the connection string says
	// otherwise. On a server whose default zone is not UTC, deadlines and
	// lease expiries would otherwise be off by the zone offset.
	if _, set := config.RuntimeParams["timezone"]; !set {
		config.RuntimeParams["timezone"] = "UTC"
	}
	db := stdlib.OpenDB(*config)

	// Configure connection pool
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &PostgresStorage{
		db:     db,
		driver: &PostgresDriver{},
	}, nil
}

// Initialize is deprecated. Use dbmate for migrations:
// dbmate -d schema/db/migrations/postgresql up
func (s *PostgresStorage) Initialize(ctx context.Context) error {
	slog.Warn("Initialize() is deprecated. Use dbmate for migrations: dbmate -d schema/db/migrations/postgresql up")
	return nil
}

// DB returns the underlying database connection.
func (s *PostgresStorage) DB() *sql.DB {
	return s.db
}

// Close closes the database connection.
func (s *PostgresStorage) Close() error {
	return s.db.Close()
}

// SetNotifyEnabled enables or disables PostgreSQL LISTEN/NOTIFY.
// When enabled, the storage will send pg_notify() calls after key operations.
func (s *PostgresStorage) SetNotifyEnabled(enabled bool) {
	s.notifyEnabled = enabled
}

// IsNotifyEnabled returns whether PostgreSQL LISTEN/NOTIFY is enabled.
func (s *PostgresStorage) IsNotifyEnabled() bool {
	return s.notifyEnabled
}

// sendNotify sends a PostgreSQL notification if enabled.
// Errors are logged but do not interrupt the main operation.
func (s *PostgresStorage) sendNotify(ctx context.Context, channel notify.NotifyChannel, payload string) {
	if !s.notifyEnabled {
		return
	}
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, "SELECT pg_notify($1, $2)", string(channel), payload)
	if err != nil {
		slog.Debug("failed to send pg_notify", "channel", channel, "error", err)
	}
}

// NotifyWorkflowResumable tells listeners that an instance is running and
// unlocked. Like the other notifications it is sent only when LISTEN/NOTIFY
// is enabled, and a failure is logged rather than returned: the resumption
// poll remains the backstop.
func (s *PostgresStorage) NotifyWorkflowResumable(ctx context.Context, instanceID, workflowName string) {
	payload, err := json.Marshal(notify.WorkflowNotification{InstanceID: instanceID, WorkflowName: workflowName})
	if err != nil {
		return
	}
	s.sendNotify(ctx, notify.ChannelWorkflowResumable, string(payload))
}

// getConn returns the appropriate database handle based on context.
func (s *PostgresStorage) getConn(ctx context.Context) Executor {
	if state, ok := ctx.Value(txKey{}).(*txState); ok {
		return state.tx
	}
	return s.db
}

// --- Transaction Manager ---

// BeginTransaction starts a new transaction.
func (s *PostgresStorage) BeginTransaction(ctx context.Context) (context.Context, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ctx, err
	}
	state := &txState{tx: tx}
	return context.WithValue(ctx, txKey{}, state), nil
}

// CommitTransaction commits the current transaction.
func (s *PostgresStorage) CommitTransaction(ctx context.Context) error {
	state, ok := ctx.Value(txKey{}).(*txState)
	if !ok {
		return fmt.Errorf("no transaction in context")
	}
	if state.conflict != nil {
		return state.conflict // rolled back by EndOnConflict
	}

	// First commit the transaction
	if err := state.tx.Commit(); err != nil {
		return err
	}

	// Execute callbacks AFTER successful commit
	for _, cb := range state.callbacks {
		if err := cb(); err != nil {
			// Log error but don't fail - commit already succeeded
			slog.Debug("post-commit callback error", "error", err)
		}
	}

	return nil
}

// RollbackTransaction rolls back the current transaction.
// Callbacks are not executed on rollback.
func (s *PostgresStorage) RollbackTransaction(ctx context.Context) error {
	state, ok := ctx.Value(txKey{}).(*txState)
	if !ok {
		return nil
	}
	if state.conflict != nil {
		return nil // rolled back by EndOnConflict
	}
	return state.tx.Rollback()
}

// InTransaction returns whether a transaction is in progress.
func (s *PostgresStorage) InTransaction(ctx context.Context) bool {
	_, ok := ctx.Value(txKey{}).(*txState)
	return ok
}

// Conn returns the database executor for the current context.
func (s *PostgresStorage) Conn(ctx context.Context) Executor {
	return s.getConn(ctx)
}

// RegisterPostCommitCallback registers a callback to be executed after a successful commit.
// Returns an error if not currently in a transaction.
func (s *PostgresStorage) RegisterPostCommitCallback(ctx context.Context, cb func() error) error {
	state, ok := ctx.Value(txKey{}).(*txState)
	if !ok {
		return fmt.Errorf("not in a transaction")
	}
	state.callbacks = append(state.callbacks, cb)
	return nil
}

// --- Instance Manager ---

// CreateInstance creates a new workflow instance.
func (s *PostgresStorage) CreateInstance(ctx context.Context, instance *WorkflowInstance) error {
	conn := s.getConn(ctx)
	framework := instanceFramework(instance)

	// Ensure workflow definition exists (required by foreign key constraint)
	// Uses ON CONFLICT DO NOTHING for idempotency
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_definitions (workflow_name, source_hash, source_code)
		VALUES ($1, $2, $3)
		ON CONFLICT (workflow_name, source_hash) DO NOTHING
	`, instance.WorkflowName, instance.SourceHash, "")
	if err != nil {
		return fmt.Errorf("failed to ensure workflow definition: %w", err)
	}

	sandboxed, err := resolveSandboxed(ctx, conn, s.driver, instance)
	if err != nil {
		return err
	}
	instance.Sandboxed = sandboxed

	// ON CONFLICT keeps a duplicate id from raising: inside a transaction
	// (the supervisor's sync activity) an error would abort it (25P02).
	res, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_instances (
			instance_id, workflow_name, status, input_data, source_hash, owner_service, framework, sandboxed, started_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (instance_id) DO NOTHING
	`, instance.InstanceID, instance.WorkflowName, instance.Status,
		string(instance.InputData), instance.SourceHash, instance.OwnerService,
		framework, sandboxedInt(sandboxed), instance.StartedAt.UTC(), instance.UpdatedAt.UTC())
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("%w: %w", ErrInstanceAlreadyExists, err)
		}
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %s", ErrInstanceAlreadyExists, instance.InstanceID)
	}
	return nil
}

// GetInstance retrieves a workflow instance by ID.
func (s *PostgresStorage) GetInstance(ctx context.Context, instanceID string) (*WorkflowInstance, error) {
	conn := s.getConn(ctx)
	row := conn.QueryRowContext(ctx, `
		SELECT instance_id, workflow_name, status, input_data, output_data,
			   current_activity_id, source_hash, owner_service, framework, sandboxed,
			   locked_by, locked_at, lock_timeout_seconds, lock_expires_at,
			   started_at, updated_at
		FROM workflow_instances WHERE instance_id = $1
	`, instanceID)

	var inst WorkflowInstance
	var inputData, outputData, activityID, sourceHash, ownerService, framework sql.NullString
	var lockedBy sql.NullString
	var sandboxed int
	var lockedAt, lockExpiresAt sql.NullTime
	var lockTimeout sql.NullInt64

	err := row.Scan(
		&inst.InstanceID, &inst.WorkflowName, &inst.Status,
		&inputData, &outputData, &activityID, &sourceHash, &ownerService, &framework, &sandboxed,
		&lockedBy, &lockedAt, &lockTimeout, &lockExpiresAt,
		&inst.StartedAt, &inst.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inst.Sandboxed = sandboxed != 0

	if inputData.Valid {
		inst.InputData = []byte(inputData.String)
	}
	if outputData.Valid {
		inst.OutputData = []byte(outputData.String)
	}
	if activityID.Valid {
		inst.CurrentActivityID = activityID.String
	}
	if sourceHash.Valid {
		inst.SourceHash = sourceHash.String
	}
	if ownerService.Valid {
		inst.OwnerService = ownerService.String
	}
	if framework.Valid {
		inst.Framework = framework.String
	}
	if lockedBy.Valid {
		inst.LockedBy = lockedBy.String
	}
	if lockedAt.Valid {
		inst.LockedAt = &lockedAt.Time
	}
	if lockTimeout.Valid {
		timeout := int(lockTimeout.Int64)
		inst.LockTimeoutSec = &timeout
	}
	if lockExpiresAt.Valid {
		inst.LockExpiresAt = &lockExpiresAt.Time
	}

	return &inst, nil
}

// UpdateInstanceStatus updates the status of a workflow instance.
func (s *PostgresStorage) UpdateInstanceStatus(ctx context.Context, instanceID string, status WorkflowStatus, errorMsg string) error {
	conn := s.getConn(ctx)
	// Note: errorMsg parameter kept for interface compatibility but ignored
	_, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET status = $1, updated_at = NOW()
		WHERE instance_id = $2
	`, status, instanceID)
	return err
}

// UpdateInstanceStatusIfLocked updates the status only while workerID holds
// the instance's lock; it answers ErrLockNotHeld otherwise.
func (s *PostgresStorage) UpdateInstanceStatusIfLocked(ctx context.Context, instanceID string, status WorkflowStatus, errorMsg, workerID string) error {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET status = $1, updated_at = NOW()
		WHERE instance_id = $2 AND locked_by = $3
		AND (status = $1 OR status NOT IN `+terminalStatusList+`)
	`, status, instanceID, workerID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return s.statusWriteRefused(ctx, instanceID, workerID)
	}
	return nil
}

// statusWriteRefused explains a fenced status write that matched no row:
// ErrLockNotHeld when the caller lost the lock, ErrInstanceTerminated when
// the instance already terminated, nil when the write was a no-op.
func (s *PostgresStorage) statusWriteRefused(ctx context.Context, instanceID, workerID string) error {
	var lockedBy sql.NullString
	var status WorkflowStatus
	err := s.getConn(ctx).QueryRowContext(ctx, `
		SELECT locked_by, status FROM workflow_instances WHERE instance_id = $1
	`, instanceID).Scan(&lockedBy, &status)
	if err == sql.ErrNoRows {
		return ErrLockNotHeld
	}
	if err != nil {
		return err
	}
	if lockedBy.String != workerID {
		return ErrLockNotHeld
	}
	if IsTerminalStatus(status) {
		return ErrInstanceTerminated
	}
	return nil
}

// UpdateInstanceActivity updates the current activity ID.
func (s *PostgresStorage) UpdateInstanceActivity(ctx context.Context, instanceID, activityID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET current_activity_id = $1, updated_at = NOW()
		WHERE instance_id = $2
	`, activityID, instanceID)
	return err
}

// UpdateInstanceOutput updates the output data.
func (s *PostgresStorage) UpdateInstanceOutput(ctx context.Context, instanceID string, outputData []byte) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET output_data = $1, status = 'completed', updated_at = NOW()
		WHERE instance_id = $2
	`, string(outputData), instanceID)
	return err
}

// UpdateInstanceOutputIfLocked updates the output only while workerID holds
// the instance's lock; it answers ErrLockNotHeld otherwise.
func (s *PostgresStorage) UpdateInstanceOutputIfLocked(ctx context.Context, instanceID string, outputData []byte, workerID string) error {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET output_data = $1, status = 'completed', updated_at = NOW()
		WHERE instance_id = $2 AND locked_by = $3
		AND (status = 'completed' OR status NOT IN `+terminalStatusList+`)
	`, string(outputData), instanceID, workerID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return s.statusWriteRefused(ctx, instanceID, workerID)
	}
	return nil
}

func (s *PostgresStorage) UpdateInstanceInputIfLocked(ctx context.Context, instanceID string, inputData []byte, workerID string) error {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET input_data = $1, updated_at = NOW()
		WHERE instance_id = $2 AND locked_by = $3
	`, string(inputData), instanceID, workerID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return s.lockLost(ctx, instanceID, workerID)
	}
	return nil
}

// CancelInstance cancels a workflow instance.
// Returns ErrWorkflowNotCancellable if the workflow is already completed, cancelled, failed, or does not exist.
func (s *PostgresStorage) CancelInstance(ctx context.Context, instanceID, reason string) error {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET status = 'cancelled', updated_at = NOW()
		WHERE instance_id = $1 AND status IN ('pending', 'running', 'waiting_for_event', 'waiting_for_timer', 'waiting_for_message', 'recurred')
	`, instanceID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrWorkflowNotCancellable
	}
	// A cancelled instance never waits again: drop its timers and channel
	// waits so nothing fires for it later.
	if _, err := conn.ExecContext(ctx, `DELETE FROM workflow_timer_subscriptions WHERE instance_id = $1`, instanceID); err != nil {
		return fmt.Errorf("failed to delete timer subscriptions: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
		UPDATE channel_subscriptions SET activity_id = NULL, timeout_at = NULL
		WHERE instance_id = $1
	`, instanceID); err != nil {
		return fmt.Errorf("failed to clear channel waits: %w", err)
	}
	return nil
}

// ListInstances lists workflow instances with cursor-based pagination and filters.
func (s *PostgresStorage) ListInstances(ctx context.Context, opts ListInstancesOptions) (*PaginationResult, error) {
	conn := s.getConn(ctx)
	query := "SELECT instance_id, workflow_name, status, started_at, updated_at FROM workflow_instances WHERE framework = 'go'"
	args := []any{}
	argN := 1

	// Handle both new and deprecated filter options
	workflowFilter := opts.WorkflowNameFilter
	if workflowFilter == "" {
		workflowFilter = opts.WorkflowName // Deprecated field
	}
	statusFilter := opts.StatusFilter
	if statusFilter == "" {
		statusFilter = opts.Status // Deprecated field
	}

	// Apply filters
	if workflowFilter != "" {
		query += fmt.Sprintf(" AND LOWER(workflow_name) LIKE LOWER($%d)", argN)
		args = append(args, "%"+workflowFilter+"%")
		argN++
	}
	if statusFilter != "" {
		query += fmt.Sprintf(" AND status = $%d", argN)
		args = append(args, statusFilter)
		argN++
	}
	if opts.InstanceIDFilter != "" {
		query += fmt.Sprintf(" AND LOWER(instance_id) LIKE LOWER($%d)", argN)
		args = append(args, "%"+opts.InstanceIDFilter+"%")
		argN++
	}
	if opts.StartedAfter != nil {
		query += fmt.Sprintf(" AND started_at > $%d", argN)
		args = append(args, opts.StartedAfter.UTC())
		argN++
	}
	if opts.StartedBefore != nil {
		query += fmt.Sprintf(" AND started_at < $%d", argN)
		args = append(args, opts.StartedBefore.UTC())
		argN++
	}

	// Handle input filters
	if len(opts.InputFilters) > 0 {
		filterBuilder := NewInputFilterBuilder(s.driver)
		filterConditions, filterArgs, err := filterBuilder.BuildFilterQuery(opts.InputFilters, argN)
		if err != nil {
			return nil, fmt.Errorf("invalid input filter: %w", err)
		}
		for _, cond := range filterConditions {
			query += " AND " + cond
		}
		args = append(args, filterArgs...)
		argN += len(filterArgs)
	}

	// Parse cursor token (format: "ISO_DATETIME||INSTANCE_ID")
	if opts.PageToken != "" {
		parts := strings.SplitN(opts.PageToken, "||", 2)
		if len(parts) == 2 {
			cursorTime, err := time.Parse(time.RFC3339Nano, parts[0])
			if err == nil {
				cursorID := parts[1]
				// For descending order: get rows where (started_at, instance_id) < (cursor_time, cursor_id)
				query += fmt.Sprintf(" AND (started_at < $%d OR (started_at = $%d AND instance_id < $%d))", argN, argN+1, argN+2)
				args = append(args, cursorTime.UTC(), cursorTime.UTC(), cursorID)
				argN += 3
			}
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50 // Default page size
	}
	// Fetch one extra to determine if there are more pages
	query += fmt.Sprintf(" ORDER BY started_at DESC, instance_id DESC LIMIT $%d", argN)
	args = append(args, limit+1)

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var instances []*WorkflowInstance
	for rows.Next() {
		var inst WorkflowInstance
		if err := rows.Scan(&inst.InstanceID, &inst.WorkflowName, &inst.Status, &inst.StartedAt, &inst.UpdatedAt); err != nil {
			return nil, err
		}
		instances = append(instances, &inst)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Determine pagination
	hasMore := len(instances) > limit
	if hasMore {
		instances = instances[:limit] // Remove the extra row
	}

	var nextPageToken string
	if hasMore && len(instances) > 0 {
		lastInst := instances[len(instances)-1]
		nextPageToken = lastInst.StartedAt.UTC().Format(time.RFC3339Nano) + "||" + lastInst.InstanceID
	}

	return &PaginationResult{
		Instances:     instances,
		NextPageToken: nextPageToken,
		HasMore:       hasMore,
	}, nil
}

// FindResumableWorkflows finds workflows with status='running' that don't have an active lock.
// These are workflows that had a message delivered and are waiting for a worker to resume them.
func (s *PostgresStorage) FindResumableWorkflows(ctx context.Context, workflowNames []string, limit int) ([]*ResumableWorkflow, error) {
	if limit <= 0 {
		limit = 100
	}
	conn := s.getConn(ctx)
	query := `
		SELECT instance_id, workflow_name
		FROM workflow_instances
		WHERE status = $1
		AND (locked_by IS NULL OR locked_by = '')
		AND framework = 'go'
	`
	args := []any{StatusRunning}
	if len(workflowNames) > 0 {
		query += fmt.Sprintf(" AND workflow_name = ANY($%d)", len(args)+1)
		args = append(args, workflowNames)
	}
	query += fmt.Sprintf(" ORDER BY updated_at ASC LIMIT $%d", len(args)+1)
	args = append(args, limit)

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var workflows []*ResumableWorkflow
	for rows.Next() {
		var wf ResumableWorkflow
		if err := rows.Scan(&wf.InstanceID, &wf.WorkflowName); err != nil {
			return nil, err
		}
		workflows = append(workflows, &wf)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return workflows, nil
}

// --- Lock Manager ---

// ClaimResumableWorkflows atomically selects claimable instances and installs
// the lease in one statement. The inner SELECT FOR UPDATE SKIP LOCKED makes
// concurrent workers take disjoint sets: rows another transaction is claiming
// are skipped instead of raced for.
func (s *PostgresStorage) ClaimResumableWorkflows(ctx context.Context, workerID string, versions []WorkflowVersion, leaseSec, limit int) ([]*ResumableWorkflow, error) {
	if limit <= 0 {
		limit = 100
	}
	if len(versions) == 0 {
		return nil, nil
	}
	conn := s.getConn(ctx)
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(leaseSec) * time.Second)

	n := 5
	filter, filterArgs := versionFilter(versions, func() string { n++; return fmt.Sprintf("$%d", n) })
	args := append([]any{StatusRunning, now, limit, workerID, expiresAt}, filterArgs...)
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`
		WITH c AS (
			SELECT instance_id FROM workflow_instances
			WHERE status = $1
			AND framework = 'go'
			AND %s
			AND (locked_by IS NULL OR locked_by = '' OR lock_expires_at < $2)
			ORDER BY updated_at ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE workflow_instances w
		SET locked_by = $4, locked_at = $2, lock_expires_at = $5, updated_at = $2
		FROM c
		WHERE w.instance_id = c.instance_id
		RETURNING w.instance_id, w.workflow_name
	`, filter), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var workflows []*ResumableWorkflow
	for rows.Next() {
		var wf ResumableWorkflow
		if err := rows.Scan(&wf.InstanceID, &wf.WorkflowName); err != nil {
			return nil, err
		}
		workflows = append(workflows, &wf)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return workflows, nil
}

// lockHolder answers the worker that holds the instance's lock, or "" when it
// is unlocked or the instance does not exist.
func (s *PostgresStorage) lockHolder(ctx context.Context, instanceID string) (string, error) {
	var lockedBy sql.NullString
	err := s.getConn(ctx).QueryRowContext(ctx, `
		SELECT locked_by FROM workflow_instances WHERE instance_id = $1
	`, instanceID).Scan(&lockedBy)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return lockedBy.String, nil
}

// lockLost checks, after a fenced write affected no row, whether the worker
// still holds the lock: it answers ErrLockNotHeld when the lock is gone, and
// nil when the lock is held (the write was a no-op for another reason).
func (s *PostgresStorage) lockLost(ctx context.Context, instanceID, workerID string) error {
	holder, err := s.lockHolder(ctx, instanceID)
	if err != nil {
		return err
	}
	if holder == workerID {
		return nil
	}
	return ErrLockNotHeld
}

// TryAcquireLock attempts to acquire a lock on a workflow instance.
// A single conditional UPDATE makes the check and the claim one atomic
// operation: the row is claimed when it is unlocked, expired, or already
// held by this worker (re-entrant), and RowsAffected is the verdict.
// Unlike the former SELECT FOR UPDATE + UPDATE pair, no separate
// transaction is needed and no inter-statement race exists.
func (s *PostgresStorage) TryAcquireLock(ctx context.Context, instanceID, workerID string, timeoutSec int) (bool, error) {
	conn := s.getConn(ctx)
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(timeoutSec) * time.Second)

	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET locked_by = $1, locked_at = $2, lock_expires_at = $3, updated_at = $2
		WHERE instance_id = $4
		AND (locked_by IS NULL OR locked_by = '' OR locked_by = $1 OR lock_expires_at < $2)
	`, workerID, now, expiresAt, instanceID)
	if err != nil {
		return false, err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	return affected > 0, nil
}

// ReleaseLock releases a lock on a workflow instance.
func (s *PostgresStorage) ReleaseLock(ctx context.Context, instanceID, workerID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET locked_by = NULL, locked_at = NULL, lock_expires_at = NULL, updated_at = NOW()
		WHERE instance_id = $1 AND locked_by = $2
	`, instanceID, workerID)
	return err
}

// ReleaseLocksOfWorker releases the instance and named system locks held
// under any lock identity of workerID, in one transaction.
func (s *PostgresStorage) ReleaseLocksOfWorker(ctx context.Context, workerID string, systemLocks ...string) (int64, error) {
	if !s.InTransaction(ctx) {
		txCtx, err := s.BeginTransaction(ctx)
		if err != nil {
			return 0, err
		}
		released, err := s.ReleaseLocksOfWorker(txCtx, workerID, systemLocks...)
		if err != nil {
			_ = s.RollbackTransaction(txCtx)
			return 0, err
		}
		if err := s.CommitTransaction(txCtx); err != nil {
			_ = s.RollbackTransaction(txCtx)
			return 0, err
		}
		return released, nil
	}

	conn := s.getConn(ctx)
	prefix, prefixChars, holderChars := lockIdentityMatch(workerID)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET locked_by = NULL, locked_at = NULL, lock_expires_at = NULL, updated_at = NOW()
		WHERE framework = 'go'
		AND length(locked_by) = $1
		AND left(locked_by, $2) = $3
	`, holderChars, prefixChars, prefix)
	if err != nil {
		return 0, err
	}
	released, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}

	for _, lockName := range systemLocks {
		if _, err := conn.ExecContext(ctx, `
			DELETE FROM system_locks
			WHERE lock_name = $1
			AND length(locked_by) = $2
			AND left(locked_by, $3) = $4
		`, lockName, holderChars, prefixChars, prefix); err != nil {
			return 0, err
		}
	}
	return released, nil
}

// RefreshLock extends the lock expiration time.
func (s *PostgresStorage) RefreshLock(ctx context.Context, instanceID, workerID string, timeoutSec int) error {
	conn := s.getConn(ctx)
	expiresAt := time.Now().UTC().Add(time.Duration(timeoutSec) * time.Second)
	result, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET lock_expires_at = $1, updated_at = NOW()
		WHERE instance_id = $2 AND locked_by = $3
	`, expiresAt, instanceID, workerID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrLockNotHeld
	}
	return nil
}

// CleanupStaleLocks cleans up expired locks and returns workflows to resume.
func (s *PostgresStorage) CleanupStaleLocks(ctx context.Context, timeoutSec int) ([]StaleWorkflowInfo, error) {
	conn := s.getConn(ctx)

	// Find stale locks (limit to 100 to prevent memory spikes)
	rows, err := conn.QueryContext(ctx, `
		SELECT instance_id, workflow_name
		FROM workflow_instances
		WHERE locked_by IS NOT NULL
		AND lock_expires_at < NOW()
		AND status IN ('running', 'waiting_for_event', 'waiting_for_timer')
		AND framework = 'go'
		LIMIT 100
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var stale []StaleWorkflowInfo
	for rows.Next() {
		var info StaleWorkflowInfo
		if err := rows.Scan(&info.InstanceID, &info.WorkflowName); err != nil {
			return nil, err
		}
		stale = append(stale, info)
	}

	// Clear stale locks (only for 'go' framework)
	_, err = conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET locked_by = NULL, locked_at = NULL, lock_expires_at = NULL, updated_at = NOW()
		WHERE locked_by IS NOT NULL AND lock_expires_at < NOW() AND framework = 'go'
	`)
	if err != nil {
		return nil, err
	}

	return stale, nil
}

// --- History Manager ---

// AppendHistory appends a history event.
func (s *PostgresStorage) AppendHistory(ctx context.Context, event *HistoryEvent) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_history (instance_id, activity_id, event_type, event_data, event_data_binary, data_type)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (instance_id, activity_id) DO NOTHING
	`, event.InstanceID, event.ActivityID, event.EventType, string(event.EventData), event.EventDataBinary, event.DataType)
	return err
}

// AppendHistoryIfLocked appends the event only while workerID holds the
// instance's lock; it answers ErrLockNotHeld otherwise. A duplicate event is
// a no-op, as for AppendHistory.
// The lock check locks the instance row as an update of it would
// (FOR NO KEY UPDATE), so the append is atomic with a lease steal: a steal waits
// for the append to commit, and an append that waited for a steal re-checks
// the new holder and is refused. A plain check reads a snapshot, and a stale
// run's record could land after the new holder loaded its history. (A share
// lock would deadlock a transaction that goes on to update the instance row,
// such as a timer firing, against a writer already waiting for it.)
func (s *PostgresStorage) AppendHistoryIfLocked(ctx context.Context, event *HistoryEvent, workerID string) error {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_history (instance_id, activity_id, event_type, event_data, event_data_binary, data_type)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE EXISTS (
			SELECT 1 FROM workflow_instances
			WHERE instance_id = $1 AND locked_by = $7
			FOR NO KEY UPDATE
		)
		ON CONFLICT (instance_id, activity_id) DO NOTHING
	`, event.InstanceID, event.ActivityID, event.EventType, string(event.EventData), event.EventDataBinary, event.DataType, workerID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return s.lockLost(ctx, event.InstanceID, workerID)
	}
	return nil
}

// GetHistoryPaginated retrieves history events with pagination.
// Returns events with id > afterID, up to limit events.
// Returns (events, hasMore, error).
func (s *PostgresStorage) GetHistoryPaginated(ctx context.Context, instanceID string, afterID int64, limit int) ([]*HistoryEvent, bool, error) {
	conn := s.getConn(ctx)
	// Fetch one extra to check if there are more events
	rows, err := conn.QueryContext(ctx, `
		SELECT id, instance_id, activity_id, event_type, event_data, event_data_binary, data_type, created_at
		FROM workflow_history
		WHERE instance_id = $1 AND id > $2
		ORDER BY id ASC
		LIMIT $3
	`, instanceID, afterID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()

	var history []*HistoryEvent
	for rows.Next() {
		var h HistoryEvent
		var eventData sql.NullString
		var eventDataBinary []byte

		if err := rows.Scan(&h.ID, &h.InstanceID, &h.ActivityID, &h.EventType, &eventData, &eventDataBinary, &h.DataType, &h.CreatedAt); err != nil {
			return nil, false, err
		}
		if eventData.Valid {
			h.EventData = []byte(eventData.String)
		}
		h.EventDataBinary = eventDataBinary
		history = append(history, &h)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	// Check if there are more events
	hasMore := len(history) > limit
	if hasMore {
		history = history[:limit] // Remove the extra event
	}

	return history, hasMore, nil
}

// GetHistoryCount returns the total number of history events for an instance.
func (s *PostgresStorage) GetHistoryCount(ctx context.Context, instanceID string) (int64, error) {
	conn := s.getConn(ctx)
	var count int64
	err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM workflow_history WHERE instance_id = $1
	`, instanceID).Scan(&count)
	return count, err
}

// GetHistoryStats counts the live history rows of an instance and sums the
// byte lengths of their payload columns, counting NULL as 0.
func (s *PostgresStorage) GetHistoryStats(ctx context.Context, instanceID string) (events int, bytes int64, err error) {
	conn := s.getConn(ctx)
	var eventCount int64
	err = conn.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(
			COALESCE(octet_length(event_data), 0) +
				COALESCE(octet_length(event_data_binary), 0)
		), 0)
		FROM workflow_history
		WHERE instance_id = $1
	`, instanceID).Scan(&eventCount, &bytes)
	return int(eventCount), bytes, err
}

// --- Timer Subscription Manager ---

// RegisterTimerSubscription registers a timer for a workflow.
func (s *PostgresStorage) RegisterTimerSubscription(ctx context.Context, sub *TimerSubscription) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_timer_subscriptions (instance_id, timer_id, expires_at, activity_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (instance_id, timer_id) DO NOTHING
	`, sub.InstanceID, sub.TimerID, sub.ExpiresAt.UTC(), sub.ActivityID)
	if err != nil {
		return err
	}

	// Send notification for timer registered
	timerPayload := notify.TimerNotification{
		InstanceID: sub.InstanceID,
		TimerID:    sub.TimerID,
		ExpiresAt:  sub.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if payloadBytes, err := json.Marshal(timerPayload); err == nil {
		s.sendNotify(ctx, notify.ChannelTimerExpired, string(payloadBytes))
	}

	return nil
}

// RemoveTimerSubscription removes a timer subscription.
func (s *PostgresStorage) RemoveTimerSubscription(ctx context.Context, instanceID, timerID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM workflow_timer_subscriptions WHERE instance_id = $1 AND timer_id = $2
	`, instanceID, timerID)
	return err
}

// RemoveTimerSubscriptionByID removes a timer subscription by primary key.
func (s *PostgresStorage) RemoveTimerSubscriptionByID(ctx context.Context, id int64) (bool, error) {
	conn := s.getConn(ctx)
	result, err := conn.ExecContext(ctx, `
		DELETE FROM workflow_timer_subscriptions WHERE id = $1
	`, id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// FindExpiredTimers finds expired timers.
func (s *PostgresStorage) FindExpiredTimers(ctx context.Context, limit int) ([]*TimerSubscription, error) {
	if limit <= 0 {
		limit = 100
	}
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT t.id, t.instance_id, t.timer_id, t.expires_at, t.activity_id, t.created_at
		FROM workflow_timer_subscriptions t
		JOIN workflow_instances w ON t.instance_id = w.instance_id
		WHERE t.expires_at <= NOW() AND w.framework = 'go'
		ORDER BY t.expires_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var timers []*TimerSubscription
	for rows.Next() {
		var t TimerSubscription
		var activityID sql.NullString
		if err := rows.Scan(&t.ID, &t.InstanceID, &t.TimerID, &t.ExpiresAt, &activityID, &t.CreatedAt); err != nil {
			return nil, err
		}
		if activityID.Valid {
			t.ActivityID = activityID.String
		}
		timers = append(timers, &t)
	}
	return timers, rows.Err()
}

// NextTimerExpiry returns the earliest pending timer expiry in UTC.
func (s *PostgresStorage) NextTimerExpiry(ctx context.Context) (time.Time, bool, error) {
	conn := s.getConn(ctx)
	var expiresAt sql.NullTime
	if err := conn.QueryRowContext(ctx, `
		SELECT MIN(t.expires_at)
		FROM workflow_timer_subscriptions t
		JOIN workflow_instances w ON t.instance_id = w.instance_id
		WHERE w.framework = 'go'
	`).Scan(&expiresAt); err != nil {
		return time.Time{}, false, err
	}
	if !expiresAt.Valid {
		return time.Time{}, false, nil
	}
	return expiresAt.Time.UTC(), true, nil
}

// --- Outbox Manager ---

// AddOutboxEvent adds an event to the outbox.
func (s *PostgresStorage) AddOutboxEvent(ctx context.Context, event *OutboxEvent) error {
	conn := s.getConn(ctx)
	data, binary, dataType := outboxDataColumns(event)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO outbox_events (event_id, event_type, event_source, event_data, event_data_binary, data_type, content_type, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, event.EventID, event.EventType, event.EventSource, data, binary, dataType, event.ContentType, event.Status)
	if err != nil {
		return err
	}

	// Send notification for outbox pending
	outboxPayload := notify.OutboxNotification{EventID: event.EventID, EventType: event.EventType}
	if payloadBytes, err := json.Marshal(outboxPayload); err == nil {
		s.sendNotify(ctx, notify.ChannelOutboxPending, string(payloadBytes))
	}

	return nil
}

// GetPendingOutboxEvents retrieves pending outbox events.
// Peek only: concurrent relayers must use ClaimOutboxEvents, which moves the
// rows to 'processing' atomically.
func (s *PostgresStorage) GetPendingOutboxEvents(ctx context.Context, limit int) ([]*OutboxEvent, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT event_id, event_type, event_source, event_data, event_data_binary, data_type, content_type, status, retry_count, created_at
		FROM outbox_events
		WHERE status = 'pending'
		ORDER BY created_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []*OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		var eventData sql.NullString

		if err := rows.Scan(&e.EventID, &e.EventType, &e.EventSource, &eventData, &e.EventDataBinary, &e.DataType, &e.ContentType, &e.Status, &e.RetryCount, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.EventData = outboxEventData(e.DataType, eventData)
		events = append(events, &e)
	}
	return events, rows.Err()
}

// ClaimOutboxEvents atomically moves a batch of events to 'processing' and
// returns them. The inner FOR UPDATE SKIP LOCKED gives concurrent relayers
// disjoint batches. claimed_at is stamped with the claim time so a claim
// left behind by a crashed relayer becomes claimable again past staleBefore.
func (s *PostgresStorage) ClaimOutboxEvents(ctx context.Context, staleBefore time.Time, limit int) ([]*OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		WITH c AS (
			SELECT event_id FROM outbox_events
			WHERE status = 'pending'
			OR (status = 'processing' AND COALESCE(claimed_at, published_at) < $1)
			ORDER BY created_at ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events o
		SET status = 'processing', claimed_at = NOW()
		FROM c
		WHERE o.event_id = c.event_id
		RETURNING o.event_id, o.event_type, o.event_source, o.event_data, o.event_data_binary, o.data_type, o.content_type, o.status, o.retry_count, o.created_at
	`, staleBefore.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []*OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		var eventData sql.NullString
		if err := rows.Scan(&e.EventID, &e.EventType, &e.EventSource, &eventData, &e.EventDataBinary, &e.DataType, &e.ContentType, &e.Status, &e.RetryCount, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.EventData = outboxEventData(e.DataType, eventData)
		events = append(events, &e)
	}
	return events, rows.Err()
}

// ReleaseOutboxEvent returns a claimed event to 'pending'.
func (s *PostgresStorage) ReleaseOutboxEvent(ctx context.Context, eventID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE outbox_events
		SET status = 'pending', claimed_at = NULL
		WHERE event_id = $1 AND status = 'processing'
	`, eventID)
	return err
}

// MarkOutboxEventSent marks an outbox event as published.
func (s *PostgresStorage) MarkOutboxEventSent(ctx context.Context, eventID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE outbox_events
		SET status = 'published', published_at = NOW(), claimed_at = NULL
		WHERE event_id = $1
	`, eventID)
	return err
}

// MarkOutboxEventFailed marks an outbox event as failed.
func (s *PostgresStorage) MarkOutboxEventFailed(ctx context.Context, eventID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE outbox_events
		SET status = 'failed', claimed_at = NULL
		WHERE event_id = $1
	`, eventID)
	return err
}

// IncrementOutboxAttempts increments the attempt count for an event.
func (s *PostgresStorage) IncrementOutboxAttempts(ctx context.Context, eventID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE outbox_events
		SET retry_count = retry_count + 1
		WHERE event_id = $1
	`, eventID)
	return err
}

// CleanupOldOutboxEvents removes old published events.
func (s *PostgresStorage) CleanupOldOutboxEvents(ctx context.Context, olderThan time.Duration) error {
	conn := s.getConn(ctx)
	threshold := time.Now().UTC().Add(-olderThan)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM outbox_events
		WHERE status = 'published' AND created_at < $1
	`, threshold)
	return err
}

// --- Compensation Manager ---

// AddCompensation adds a compensation entry.
func (s *PostgresStorage) AddCompensation(ctx context.Context, entry *CompensationEntry) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_compensations (instance_id, activity_id, activity_name, args)
		VALUES ($1, $2, $3, $4)
	`, entry.InstanceID, entry.ActivityID, entry.ActivityName, string(entry.Args))
	return err
}

// ClearCompensations removes every compensation registered for the instance.
func (s *PostgresStorage) ClearCompensations(ctx context.Context, instanceID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `DELETE FROM workflow_compensations WHERE instance_id = $1`, instanceID)
	return err
}

// GetCompensations retrieves compensations for a workflow in LIFO order.
func (s *PostgresStorage) GetCompensations(ctx context.Context, instanceID string) ([]*CompensationEntry, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT id, instance_id, activity_id, activity_name, args, created_at
		FROM workflow_compensations
		WHERE instance_id = $1
		ORDER BY created_at DESC, id DESC
	`, instanceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var comps []*CompensationEntry
	for rows.Next() {
		var c CompensationEntry
		var args sql.NullString
		if err := rows.Scan(&c.ID, &c.InstanceID, &c.ActivityID, &c.ActivityName, &args, &c.CreatedAt); err != nil {
			return nil, err
		}
		if args.Valid {
			c.Args = []byte(args.String)
		}
		comps = append(comps, &c)
	}
	return comps, rows.Err()
}

// ========================================
// Channel Manager
// ========================================

// lockChannel takes the insert lock of channel (SEMANTICS §3, see
// channel_lock.go) in the transaction that conn runs on.
func (s *PostgresStorage) lockChannel(ctx context.Context, conn Executor, channel string) error {
	_, err := conn.ExecContext(ctx, pgChannelLock, channel)
	return err
}

// insertOnChannel runs insert, which inserts into channel_messages on
// channel, under the channel's insert lock: in the caller's transaction, or
// in a short transaction of its own outside one. The advisory lock is held
// only while a transaction is open, and an autocommit statement would
// release it before the insert.
func (s *PostgresStorage) insertOnChannel(ctx context.Context, channel string, insert func(conn Executor) error) error {
	if s.InTransaction(ctx) {
		if err := TransactionConflict(ctx); err != nil {
			return err
		}
		conn := s.getConn(ctx)
		if err := s.lockChannel(ctx, conn, channel); err != nil {
			return EndOnConflict(ctx, err)
		}
		return EndOnConflict(ctx, insert(conn))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockChannel(ctx, tx, channel); err != nil {
		return err
	}
	if err := insert(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// PublishToChannel publishes a message to a channel.
func (s *PostgresStorage) PublishToChannel(ctx context.Context, channelName string, dataJSON, metadata []byte) (int64, error) {
	var dataStr, metadataStr sql.NullString
	if dataJSON != nil {
		dataStr = sql.NullString{String: string(dataJSON), Valid: true}
	}
	if metadata != nil {
		metadataStr = sql.NullString{String: string(metadata), Valid: true}
	}

	var id int64
	var messageID string
	err := s.insertOnChannel(ctx, channelName, func(conn Executor) error {
		return conn.QueryRowContext(ctx, `
			INSERT INTO channel_messages (channel, data, metadata, message_id, data_type)
			VALUES ($1, $2, $3, gen_random_uuid()::text, 'json')
			RETURNING id, message_id
		`, channelName, dataStr, metadataStr).Scan(&id, &messageID)
	})
	if err != nil {
		return 0, err
	}

	s.notifyChannelMessage(ctx, channelName, messageID)
	return id, nil
}

// notifyChannelMessage tells the listeners of every runtime that a message
// on channelName was stored. Inside a transaction the notification goes out
// when the transaction commits, and not at all if it rolls back.
func (s *PostgresStorage) notifyChannelMessage(ctx context.Context, channelName, messageID string) {
	payload, err := json.Marshal(notify.ChannelMessageNotification{Channel: channelName, MessageID: messageID})
	if err != nil {
		return
	}
	s.sendNotify(ctx, notify.ChannelChannelMessage, string(payload))
}

// PublishBinaryToChannel publishes a message whose data is bytes.
func (s *PostgresStorage) PublishBinaryToChannel(ctx context.Context, channelName string, data, metadata []byte) (int64, error) {
	var metadataStr sql.NullString
	if metadata != nil {
		metadataStr = sql.NullString{String: string(metadata), Valid: true}
	}
	if data == nil {
		data = []byte{} // a binary message always has its bytes
	}

	var id int64
	var messageID string
	err := s.insertOnChannel(ctx, channelName, func(conn Executor) error {
		return conn.QueryRowContext(ctx, `
			INSERT INTO channel_messages (channel, data_binary, metadata, message_id, data_type)
			VALUES ($1, $2, $3, gen_random_uuid()::text, 'binary')
			RETURNING id, message_id
		`, channelName, data, metadataStr).Scan(&id, &messageID)
	})
	if err != nil {
		return 0, err
	}

	s.notifyChannelMessage(ctx, channelName, messageID)
	return id, nil
}

// SubscribeToChannel subscribes an instance to a channel.
// For broadcast mode, it initializes the delivery cursor to the current max message ID
// so that only messages published after subscription are received.
func (s *PostgresStorage) SubscribeToChannel(ctx context.Context, instanceID, channelName string, mode ChannelMode) error {
	conn := s.getConn(ctx)

	// Insert subscription
	_, err := conn.ExecContext(ctx, `
		INSERT INTO channel_subscriptions (instance_id, channel, mode)
		VALUES ($1, $2, $3)
		ON CONFLICT (instance_id, channel) DO UPDATE SET mode = EXCLUDED.mode
	`, instanceID, channelName, string(mode))
	if err != nil {
		return err
	}

	// For broadcast mode, initialize the delivery cursor to current max message ID
	// This ensures new subscribers only receive messages published after subscription
	if mode == ChannelModeBroadcast {
		if isOwnDirectChannel(instanceID, channelName) {
			// The instance's own direct channel is a mailbox: the messages
			// sent to it before the subscription are delivered too.
			_, err = conn.ExecContext(ctx, `
				INSERT INTO channel_delivery_cursors (instance_id, channel, last_delivered_id)
				VALUES ($1, $2, 0)
				ON CONFLICT (instance_id, channel) DO NOTHING
			`, instanceID, channelName)
		} else {
			_, err = conn.ExecContext(ctx, `
				INSERT INTO channel_delivery_cursors (instance_id, channel, last_delivered_id)
				SELECT $1, $2, COALESCE(MAX(id), 0)
				FROM channel_messages
				WHERE channel = $2
				ON CONFLICT (instance_id, channel) DO NOTHING
			`, instanceID, channelName)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

// UnsubscribeFromChannel unsubscribes an instance from a channel.
func (s *PostgresStorage) UnsubscribeFromChannel(ctx context.Context, instanceID, channelName string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM channel_subscriptions WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName)
	return err
}

// GetChannelSubscription retrieves a subscription for an instance and channel.
func (s *PostgresStorage) GetChannelSubscription(ctx context.Context, instanceID, channelName string) (*ChannelSubscription, error) {
	conn := s.getConn(ctx)
	row := conn.QueryRowContext(ctx, `
		SELECT id, instance_id, channel, mode, timeout_at, COALESCE(activity_id, ''), subscribed_at
		FROM channel_subscriptions
		WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName)

	var sub ChannelSubscription
	var modeStr string
	var timeoutAt sql.NullTime
	err := row.Scan(&sub.ID, &sub.InstanceID, &sub.Channel, &modeStr, &timeoutAt, &sub.ActivityID, &sub.SubscribedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sub.Mode = ChannelMode(modeStr)
	if timeoutAt.Valid {
		sub.TimeoutAt = &timeoutAt.Time
	}
	return &sub, nil
}

// GetChannelMode retrieves the mode for a channel (from any existing subscription).
// Returns empty string if no subscriptions exist.
func (s *PostgresStorage) GetChannelMode(ctx context.Context, channelName string) (ChannelMode, error) {
	conn := s.getConn(ctx)
	row := conn.QueryRowContext(ctx, `
		SELECT mode FROM channel_subscriptions WHERE channel = $1 LIMIT 1
	`, channelName)

	var modeStr string
	if err := row.Scan(&modeStr); err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return ChannelMode(modeStr), nil
}

// RegisterChannelReceiveAndReleaseLock atomically registers a channel receive wait and releases the lock.
func (s *PostgresStorage) RegisterChannelReceiveAndReleaseLock(ctx context.Context, instanceID, channelName, workerID, activityID string, timeoutAt *time.Time, alsoChannels ...string) (bool, error) {
	var needTx bool
	if !s.InTransaction(ctx) {
		var err error
		ctx, err = s.BeginTransaction(ctx)
		if err != nil {
			return false, err
		}
		needTx = true
		defer func() {
			if needTx {
				_ = s.RollbackTransaction(ctx)
			}
		}()
	}

	conn := s.getConn(ctx)

	// A publish committed between the caller's pending check and this
	// registration would never be delivered to a freshly registered wait;
	// detect it here and keep the instance running instead of suspending.
	channels := waitChannels(channelName, alsoChannels)
	pending := false
	for _, ch := range channels {
		p, err := s.hasPendingChannelMessage(ctx, instanceID, ch)
		if err != nil {
			return false, err
		}
		pending = pending || p
	}
	if pending {
		res, err := conn.ExecContext(ctx, `
			UPDATE workflow_instances
			SET locked_by = NULL, locked_at = NULL, lock_expires_at = NULL, updated_at = NOW()
			WHERE instance_id = $1 AND locked_by = $2
		`, instanceID, workerID)
		if err != nil {
			return false, err
		}
		if err := heldByCaller(res); err != nil {
			return false, err
		}
		if needTx {
			if err := s.CommitTransaction(ctx); err != nil {
				return false, err
			}
			needTx = false
		}
		return false, nil
	}

	// Suspend and release first, fenced on the caller's lock: a run that lost
	// its lease must not overwrite the live run's wait registration.
	res, err := conn.ExecContext(ctx, `
		UPDATE workflow_instances
		SET status = $1, locked_by = NULL, locked_at = NULL, lock_expires_at = NULL, updated_at = NOW()
		WHERE instance_id = $2 AND locked_by = $3
		AND status NOT IN `+terminalStatusList+`
	`, StatusWaitingForMessage, instanceID, workerID)
	if err != nil {
		return false, err
	}
	if err := heldByCaller(res); err != nil {
		if refused := s.statusWriteRefused(ctx, instanceID, workerID); refused != nil {
			return false, refused
		}
		return false, err
	}

	// Update subscription to set timeout and activity ID (non-null = waiting).
	// The timeout is kept on the first channel only, so it fires once.
	for i, ch := range channels {
		deadline := utcTimePtr(timeoutAt)
		if i > 0 {
			deadline = nil
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE channel_subscriptions
			SET timeout_at = $1, activity_id = $2
			WHERE instance_id = $3 AND channel = $4
		`, deadline, activityID, instanceID, ch); err != nil {
			return false, err
		}
	}

	if needTx {
		if err := s.CommitTransaction(ctx); err != nil {
			return false, err
		}
		needTx = false
	}
	return true, nil
}

// hasPendingChannelMessage reports whether the instance has an undelivered
// message on the channel, using the same semantics as
// GetPendingChannelMessagesForInstance. It must be called on a connection or
// transaction that sees a consistent snapshot (inside the registration tx).
func (s *PostgresStorage) hasPendingChannelMessage(ctx context.Context, instanceID, channelName string) (bool, error) {
	conn := s.getConn(ctx)

	var mode string
	err := conn.QueryRowContext(ctx, `
		SELECT mode FROM channel_subscriptions
		WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName).Scan(&mode)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	var exists bool
	if mode == string(ChannelModeCompeting) {
		err = conn.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM channel_messages m
				LEFT JOIN channel_message_claims c ON m.message_id = c.message_id
				LEFT JOIN workflow_instances ci ON c.instance_id = ci.instance_id
				WHERE m.channel = $1 AND (
					c.message_id IS NULL
					OR c.instance_id = $2
					OR c.claimed_at < $3
					OR ci.status IN ('completed', 'failed', 'cancelled')
				)
			)
		`, channelName, instanceID, time.Now().UTC().Add(-ChannelClaimStaleSeconds*time.Second)).Scan(&exists)
	} else {
		err = conn.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM channel_messages m
				LEFT JOIN channel_delivery_cursors dc
					ON dc.instance_id = $1 AND dc.channel = $2
				WHERE m.channel = $2 AND m.id > COALESCE(dc.last_delivered_id, 0)
			)
		`, instanceID, channelName).Scan(&exists)
	}
	if err != nil {
		return false, err
	}
	return exists, nil
}

func (s *PostgresStorage) RequeueChannelWaitsWithPending(ctx context.Context) (int, error) {
	var needTx bool
	if !s.InTransaction(ctx) {
		var err error
		ctx, err = s.BeginTransaction(ctx)
		if err != nil {
			return 0, err
		}
		needTx = true
		defer func() {
			if needTx {
				_ = s.RollbackTransaction(ctx)
			}
		}()
	}
	conn := s.getConn(ctx)

	// Candidates first, then a conditional flip per instance: an UPDATE of
	// workflow_instances cannot read workflow_instances in its own subquery
	// on MySQL (error 1093), and the flipped instance's wait is cleared with
	// it so its stale activity id and deadline cannot fire later.
	stale := time.Now().UTC().Add(-ChannelClaimStaleSeconds * time.Second)
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT w.instance_id
		FROM workflow_instances w
		JOIN channel_subscriptions s ON s.instance_id = w.instance_id
		WHERE w.status = $1 AND w.locked_by IS NULL
		AND s.activity_id IS NOT NULL AND s.activity_id != ''
		AND (
			(s.mode = $2 AND EXISTS (
				SELECT 1 FROM channel_messages m
				LEFT JOIN channel_message_claims c ON m.message_id = c.message_id
				LEFT JOIN workflow_instances ci ON c.instance_id = ci.instance_id
				WHERE m.channel = s.channel AND (
					c.message_id IS NULL
					OR c.instance_id = s.instance_id
					OR c.claimed_at < $3
					OR ci.status IN `+terminalStatusList+`
				)
			))
			OR
			(s.mode != $2 AND EXISTS (
				SELECT 1 FROM channel_messages m
				LEFT JOIN channel_delivery_cursors dc
					ON dc.instance_id = s.instance_id AND dc.channel = s.channel
				WHERE m.channel = s.channel AND m.id > COALESCE(dc.last_delivered_id, 0)
			))
		)
	`, StatusWaitingForMessage, string(ChannelModeCompeting), stale)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	requeued := 0
	for _, id := range ids {
		res, err := conn.ExecContext(ctx, `
			UPDATE workflow_instances SET status = $1, updated_at = NOW()
			WHERE instance_id = $2 AND status = $3 AND locked_by IS NULL
		`, StatusRunning, id, StatusWaitingForMessage)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return 0, err
		} else if n == 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE channel_subscriptions SET activity_id = NULL, timeout_at = NULL
			WHERE instance_id = $1
		`, id); err != nil {
			return 0, err
		}
		requeued++
	}

	if needTx {
		if err := s.CommitTransaction(ctx); err != nil {
			return 0, err
		}
		needTx = false
	}
	return requeued, nil
}

// GetPendingChannelMessages retrieves pending messages for a channel after a given ID.
func (s *PostgresStorage) GetPendingChannelMessages(ctx context.Context, channelName string, afterID int64, limit int) ([]*ChannelMessage, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT id, channel, data_type, data, data_binary, metadata, published_at
		FROM channel_messages
		WHERE channel = $1 AND id > $2
		ORDER BY id ASC
		LIMIT $3
	`, channelName, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var messages []*ChannelMessage
	for rows.Next() {
		var msg ChannelMessage
		var data, metadata sql.NullString
		var dataBinary []byte
		err := rows.Scan(&msg.ID, &msg.Channel, &msg.DataType, &data, &dataBinary, &metadata, &msg.PublishedAt)
		if err != nil {
			return nil, err
		}
		if data.Valid {
			msg.Data = []byte(data.String)
		}
		msg.DataBinary = dataBinary
		if metadata.Valid {
			msg.Metadata = []byte(metadata.String)
		}
		messages = append(messages, &msg)
	}
	return messages, rows.Err()
}

// GetPendingChannelMessagesForInstance gets pending messages for a specific subscriber.
// For broadcast mode: Returns messages with id > cursor (messages not yet seen by this instance)
// For competing mode: Returns unclaimed messages (not yet claimed by any instance)
func (s *PostgresStorage) GetPendingChannelMessagesForInstance(ctx context.Context, instanceID, channelName string) ([]*ChannelMessage, error) {
	conn := s.getConn(ctx)

	// First, get the subscription to determine mode
	var mode string
	err := conn.QueryRowContext(ctx, `
		SELECT mode FROM channel_subscriptions
		WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName).Scan(&mode)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil // Not subscribed
		}
		return nil, err
	}

	var query string
	var args []any

	if mode == string(ChannelModeBroadcast) {
		// Broadcast mode: Get messages after the cursor
		var cursorID int64
		err := conn.QueryRowContext(ctx, `
			SELECT COALESCE(last_delivered_id, 0) FROM channel_delivery_cursors
			WHERE instance_id = $1 AND channel = $2
		`, instanceID, channelName).Scan(&cursorID)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}

		query = `
			SELECT id, channel, data_type, data, data_binary, metadata, published_at
			FROM channel_messages
			WHERE channel = $1 AND id > $2
			ORDER BY id ASC
			LIMIT 10
		`
		args = []any{channelName, cursorID}
	} else {
		// Competing mode: messages no live other instance has claimed. Claims
		// by this instance stay visible so a replay can drain them after a
		// crash; stale claims and claims by terminal owners are void.
		query = `
			SELECT m.id, m.channel, m.data_type, m.data, m.data_binary, m.metadata, m.published_at
			FROM channel_messages m
			LEFT JOIN channel_message_claims c ON m.message_id = c.message_id
			LEFT JOIN workflow_instances ci ON c.instance_id = ci.instance_id
			WHERE m.channel = $1 AND (
				c.message_id IS NULL
				OR c.instance_id = $2
				OR c.claimed_at < $3
				OR ci.status IN ('completed', 'failed', 'cancelled')
			)
			ORDER BY m.id ASC
			LIMIT 10
		`
		args = []any{channelName, instanceID, time.Now().UTC().Add(-ChannelClaimStaleSeconds * time.Second)}
	}

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var messages []*ChannelMessage
	for rows.Next() {
		var msg ChannelMessage
		var data, metadata sql.NullString
		var dataBinary []byte
		err := rows.Scan(&msg.ID, &msg.Channel, &msg.DataType, &data, &dataBinary, &metadata, &msg.PublishedAt)
		if err != nil {
			return nil, err
		}
		if data.Valid {
			msg.Data = []byte(data.String)
		}
		msg.DataBinary = dataBinary
		if metadata.Valid {
			msg.Metadata = []byte(metadata.String)
		}
		messages = append(messages, &msg)
	}
	return messages, rows.Err()
}

// ClaimChannelMessage claims a message for competing mode.
func (s *PostgresStorage) ClaimChannelMessage(ctx context.Context, messageID int64, instanceID string) (bool, error) {
	conn := s.getConn(ctx)

	// Lock the message row first and resolve its message_id UUID, which the
	// claims table references. Every claimer does this, so competing claims
	// of one message queue up here: inside a transaction the loser waits for
	// the winner to commit and then finds the message consumed, instead of
	// inserting a claim that references a message deleted under it (a
	// foreign key error that would abort its transaction).
	var messageUUID string
	err := conn.QueryRowContext(ctx, `
		SELECT message_id FROM channel_messages WHERE id = $1 FOR UPDATE
	`, messageID).Scan(&messageUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	result, err := conn.ExecContext(ctx, `
		INSERT INTO channel_message_claims (message_id, instance_id)
		VALUES ($2, $1)
		ON CONFLICT (message_id) DO NOTHING
	`, instanceID, messageUUID)
	if err != nil {
		return false, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return false, err
	} else if affected > 0 {
		return true, nil
	}

	// Take over our own claim (idempotent), a stale claim, or one whose owner
	// reached a terminal status without consuming the message.
	now := time.Now().UTC()
	result, err = conn.ExecContext(ctx, `
		UPDATE channel_message_claims
		SET instance_id = $1, claimed_at = $4
		WHERE message_id = $2
			AND (instance_id = $1
				OR claimed_at < $3
				OR instance_id IN (
					SELECT instance_id FROM workflow_instances
					WHERE status IN ('completed', 'failed', 'cancelled')
				))
	`, instanceID, messageUUID, now.Add(-ChannelClaimStaleSeconds*time.Second), now)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// DeleteChannelMessage deletes a message from the channel.
func (s *PostgresStorage) DeleteChannelMessage(ctx context.Context, messageID int64) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM channel_message_claims
		WHERE message_id = (SELECT message_id FROM channel_messages WHERE id = $1)
	`, messageID)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `DELETE FROM channel_messages WHERE id = $1`, messageID)
	return err
}

// UpdateDeliveryCursor updates the delivery cursor for broadcast mode.
func (s *PostgresStorage) UpdateDeliveryCursor(ctx context.Context, instanceID, channelName string, lastMessageID int64) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO channel_delivery_cursors (instance_id, channel, last_delivered_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (instance_id, channel) DO UPDATE SET last_delivered_id = EXCLUDED.last_delivered_id, updated_at = NOW()
	`, instanceID, channelName, lastMessageID)
	return err
}

// GetDeliveryCursor gets the current delivery cursor for an instance and channel.
func (s *PostgresStorage) GetDeliveryCursor(ctx context.Context, instanceID, channelName string) (int64, error) {
	conn := s.getConn(ctx)
	var lastDeliveredID int64
	err := conn.QueryRowContext(ctx, `
		SELECT last_delivered_id FROM channel_delivery_cursors
		WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName).Scan(&lastDeliveredID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return lastDeliveredID, err
}

// GetChannelSubscribersWaiting finds subscribers waiting for messages on a channel.
// Returns all waiting subscribers regardless of framework - delivery is handled by Lock-First pattern.
func (s *PostgresStorage) GetChannelSubscribersWaiting(ctx context.Context, channelName string) ([]*ChannelSubscription, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT id, instance_id, channel, mode, timeout_at, COALESCE(activity_id, ''), subscribed_at
		FROM channel_subscriptions
		WHERE channel = $1 AND activity_id IS NOT NULL
	`, channelName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []*ChannelSubscription
	for rows.Next() {
		var sub ChannelSubscription
		var modeStr string
		var timeoutAt sql.NullTime
		err := rows.Scan(&sub.ID, &sub.InstanceID, &sub.Channel, &modeStr, &timeoutAt, &sub.ActivityID, &sub.SubscribedAt)
		if err != nil {
			return nil, err
		}
		sub.Mode = ChannelMode(modeStr)
		if timeoutAt.Valid {
			sub.TimeoutAt = &timeoutAt.Time
		}
		subs = append(subs, &sub)
	}
	return subs, rows.Err()
}

// ClearChannelWaitingState ends the wait registered on an instance's
// subscription to channelName, on every subscription it is registered on (a
// WaitEvent wait is registered on the event type and the instance's direct
// channel).
func (s *PostgresStorage) ClearChannelWaitingState(ctx context.Context, instanceID, channelName string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		UPDATE channel_subscriptions
		SET activity_id = NULL, timeout_at = NULL
		WHERE instance_id = $1 AND (channel = $2 OR activity_id IN (
			SELECT activity_id FROM channel_subscriptions
			WHERE instance_id = $1 AND channel = $2 AND activity_id IS NOT NULL AND activity_id != ''
		))
	`, instanceID, channelName)
	return err
}

// DeliverChannelMessage delivers a message to a waiting subscriber.
func (s *PostgresStorage) DeliverChannelMessage(ctx context.Context, instanceID string, message *ChannelMessage) error {
	conn := s.getConn(ctx)

	// Record message receipt in history
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_history (instance_id, activity_id, event_type, event_data, data_type)
		VALUES ($1, $2, 'channel_message_received', $3, 'json')
	`, instanceID, fmt.Sprintf("channel:%s:%d", message.Channel, message.ID), string(message.Data))
	if err != nil {
		return err
	}

	// Clear waiting state
	return s.ClearChannelWaitingState(ctx, instanceID, message.Channel)
}

// DeliverChannelMessageWithLock delivers to a waiting subscriber the oldest
// message it may receive now (nextDelivery), using the Lock-First pattern.
// Returns nil result if lock could not be acquired (another worker will
// handle it) or there is nothing to deliver.
func (s *PostgresStorage) DeliverChannelMessageWithLock(
	ctx context.Context,
	instanceID string,
	channelName string,
	trigger *ChannelMessage,
	workerID string,
	lockTimeoutSec int,
) (*ChannelDeliveryResult, error) {
	// One transaction: the claim, the receive record, the consume-delete, the
	// cursor and the status flip land together or not at all. A crash in
	// between must not leave a consumed message without its receive, or a
	// recorded receive whose wait is still open to a second message.
	if !s.InTransaction(ctx) {
		txCtx, err := s.BeginTransaction(ctx)
		if err != nil {
			return nil, err
		}
		res, err := s.DeliverChannelMessageWithLock(txCtx, instanceID, channelName, trigger, workerID, lockTimeoutSec)
		if err != nil || res == nil {
			_ = s.RollbackTransaction(txCtx)
			return res, err
		}
		if err := s.CommitTransaction(txCtx); err != nil {
			return nil, err
		}
		return res, nil
	}
	conn := s.getConn(ctx)

	// Step 1: Try to acquire lock (Lock-First pattern)
	acquired, err := s.TryAcquireLock(ctx, instanceID, workerID, lockTimeoutSec)
	if err != nil {
		return nil, err
	}
	if !acquired {
		// Another worker has the lock, skip this delivery
		return nil, nil
	}

	// Step 2: Get workflow info and subscription activity ID
	var workflowName string
	var status WorkflowStatus
	err = conn.QueryRowContext(ctx, `
		SELECT workflow_name, status FROM workflow_instances WHERE instance_id = $1
	`, instanceID).Scan(&workflowName, &status)
	if err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to get workflow info: %w", err)
	}

	// Get the activity ID from the subscription (stored when Receive was called)
	var historyActivityID string
	err = conn.QueryRowContext(ctx, `
		SELECT COALESCE(activity_id, '') FROM channel_subscriptions
		WHERE instance_id = $1 AND channel = $2
	`, instanceID, channelName).Scan(&historyActivityID)
	if err != nil && err != sql.ErrNoRows {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to get subscription info: %w", err)
	}
	// Only a subscriber that is waiting on this channel takes a message:
	// the history slot it fills is that wait's activity id. Anyone else —
	// resumed in the meantime, terminated, never waiting — leaves the message
	// pending for its next Receive instead of having it recorded where no
	// Receive will ever read it (and, in competing mode, deleted).
	if status != StatusWaitingForMessage || historyActivityID == "" {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, nil
	}

	// The message to deliver is the oldest the wait may take now, not the
	// trigger (nextDelivery). A competing one is claimed for this instance
	// first so other competing subscribers cannot also consume it.
	subs, err := waitSubscriptions(ctx, conn, s.driver, instanceID, historyActivityID)
	if err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to get the wait's subscriptions: %w", err)
	}
	message, mode, err := nextDelivery(ctx, s, instanceID, subs)
	if err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, err
	}
	if message == nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, nil
	}

	// Step 3: Record message in history using the correct activity ID
	wrappedJSON := ReceivedMessageRecord(message.Channel, message)

	_, err = conn.ExecContext(ctx, `
		INSERT INTO workflow_history (instance_id, activity_id, event_type, event_data, data_type)
		VALUES ($1, $2, 'ChannelMessageReceived', $3, 'json')
	`, instanceID, historyActivityID, string(wrappedJSON))
	if err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to record history: %w", err)
	}

	// Competing mode consumes the message: delete it (cascading the claim)
	// once history is durable so it cannot be delivered again.
	if mode == ChannelModeCompeting {
		if _, err := conn.ExecContext(ctx, `DELETE FROM channel_message_claims WHERE message_id = (SELECT message_id FROM channel_messages WHERE id = $1)`, message.ID); err != nil {
			_ = s.ReleaseLock(ctx, instanceID, workerID)
			return nil, fmt.Errorf("failed to delete consumed claim: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM channel_messages WHERE id = $1`, message.ID); err != nil {
			_ = s.ReleaseLock(ctx, instanceID, workerID)
			return nil, fmt.Errorf("failed to delete consumed message: %w", err)
		}
	}

	// Step 3.5: Update delivery cursor for broadcast mode
	// This prevents duplicate message delivery when workflow resumes
	if mode == ChannelModeBroadcast {
		_, err = conn.ExecContext(ctx, `
			INSERT INTO channel_delivery_cursors (instance_id, channel, last_delivered_id)
			VALUES ($1, $2, $3)
			ON CONFLICT (instance_id, channel)
			DO UPDATE SET last_delivered_id = EXCLUDED.last_delivered_id, updated_at = NOW()
		`, instanceID, message.Channel, message.ID)
		if err != nil {
			_ = s.ReleaseLock(ctx, instanceID, workerID)
			return nil, fmt.Errorf("failed to update delivery cursor: %w", err)
		}
	}

	// Step 4: Clear waiting state
	if err := s.ClearChannelWaitingState(ctx, instanceID, channelName); err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to clear waiting state: %w", err)
	}

	// Step 5: Update status to 'running'
	_, err = conn.ExecContext(ctx, `
		UPDATE workflow_instances SET status = $1, updated_at = NOW()
		WHERE instance_id = $2 AND status = $3
	`, StatusRunning, instanceID, StatusWaitingForMessage)
	if err != nil {
		_ = s.ReleaseLock(ctx, instanceID, workerID)
		return nil, fmt.Errorf("failed to update status: %w", err)
	}

	// Step 6: Release lock (workflow will be picked up by resumption task)
	if err := s.ReleaseLock(ctx, instanceID, workerID); err != nil {
		return nil, fmt.Errorf("failed to release lock: %w", err)
	}

	// Send notification that workflow is resumable
	s.NotifyWorkflowResumable(ctx, instanceID, workflowName)

	return &ChannelDeliveryResult{
		InstanceID:   instanceID,
		WorkflowName: workflowName,
		ActivityID:   historyActivityID,
		Channel:      message.Channel,
		MessageID:    message.ID,
	}, nil
}

// CleanupOldChannelMessages removes old channel messages.
func (s *PostgresStorage) CleanupOldChannelMessages(ctx context.Context, olderThan time.Duration) error {
	conn := s.getConn(ctx)
	threshold := time.Now().UTC().Add(-olderThan)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM channel_messages WHERE published_at < $1
	`, threshold)
	return err
}

// FindExpiredChannelSubscriptions finds channel subscriptions that have timed out.
func (s *PostgresStorage) FindExpiredChannelSubscriptions(ctx context.Context, limit int) ([]*ChannelSubscription, error) {
	if limit <= 0 {
		limit = 100
	}
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT cs.id, cs.instance_id, cs.channel, cs.mode, cs.timeout_at, COALESCE(cs.activity_id, ''), cs.subscribed_at
		FROM channel_subscriptions cs
		JOIN workflow_instances w ON cs.instance_id = w.instance_id
		WHERE cs.activity_id IS NOT NULL AND cs.timeout_at IS NOT NULL AND cs.timeout_at < NOW()
		AND w.framework = 'go'
		ORDER BY cs.timeout_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []*ChannelSubscription
	for rows.Next() {
		var sub ChannelSubscription
		var modeStr string
		var timeoutAt sql.NullTime
		err := rows.Scan(&sub.ID, &sub.InstanceID, &sub.Channel, &modeStr, &timeoutAt, &sub.ActivityID, &sub.SubscribedAt)
		if err != nil {
			return nil, err
		}
		sub.Mode = ChannelMode(modeStr)
		if timeoutAt.Valid {
			sub.TimeoutAt = &timeoutAt.Time
		}
		subs = append(subs, &sub)
	}
	return subs, rows.Err()
}

// NextChannelTimeout returns the earliest pending channel wait timeout in UTC.
func (s *PostgresStorage) NextChannelTimeout(ctx context.Context) (time.Time, bool, error) {
	conn := s.getConn(ctx)
	var timeoutAt sql.NullTime
	if err := conn.QueryRowContext(ctx, `
		SELECT MIN(cs.timeout_at)
		FROM channel_subscriptions cs
		JOIN workflow_instances w ON cs.instance_id = w.instance_id
		WHERE cs.activity_id IS NOT NULL AND cs.timeout_at IS NOT NULL
		AND w.framework = 'go'
	`).Scan(&timeoutAt); err != nil {
		return time.Time{}, false, err
	}
	if !timeoutAt.Valid {
		return time.Time{}, false, nil
	}
	return timeoutAt.Time.UTC(), true, nil
}

// ========================================
// Group Manager
// ========================================

// JoinGroup adds an instance to a group.
func (s *PostgresStorage) JoinGroup(ctx context.Context, instanceID, groupName string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_group_memberships (instance_id, group_name)
		VALUES ($1, $2)
		ON CONFLICT (instance_id, group_name) DO NOTHING
	`, instanceID, groupName)
	return err
}

// LeaveGroup removes an instance from a group.
func (s *PostgresStorage) LeaveGroup(ctx context.Context, instanceID, groupName string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM workflow_group_memberships WHERE instance_id = $1 AND group_name = $2
	`, instanceID, groupName)
	return err
}

// GetGroupMembers retrieves all instance IDs in a group.
func (s *PostgresStorage) GetGroupMembers(ctx context.Context, groupName string) ([]string, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT instance_id FROM workflow_group_memberships WHERE group_name = $1
	`, groupName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var members []string
	for rows.Next() {
		var instanceID string
		if err := rows.Scan(&instanceID); err != nil {
			return nil, err
		}
		members = append(members, instanceID)
	}
	return members, rows.Err()
}

// LeaveAllGroups removes an instance from all groups.
func (s *PostgresStorage) LeaveAllGroups(ctx context.Context, instanceID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM workflow_group_memberships WHERE instance_id = $1
	`, instanceID)
	return err
}

// ========================================
// System Lock Manager
// ========================================

// TryAcquireSystemLock attempts to acquire a system lock.
func (s *PostgresStorage) TryAcquireSystemLock(ctx context.Context, lockName, workerID string, timeoutSec int) (bool, error) {
	conn := s.getConn(ctx)
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(timeoutSec) * time.Second)

	// Try to insert or update if expired or same worker
	result, err := conn.ExecContext(ctx, `
		INSERT INTO system_locks (lock_name, locked_by, locked_at, lock_expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (lock_name) DO UPDATE SET
			locked_by = EXCLUDED.locked_by,
			locked_at = EXCLUDED.locked_at,
			lock_expires_at = EXCLUDED.lock_expires_at
		WHERE system_locks.lock_expires_at < NOW() OR system_locks.locked_by = EXCLUDED.locked_by
	`, lockName, workerID, now, expiresAt)
	if err != nil {
		return false, err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ReleaseSystemLock releases a system lock.
func (s *PostgresStorage) ReleaseSystemLock(ctx context.Context, lockName, workerID string) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM system_locks WHERE lock_name = $1 AND locked_by = $2
	`, lockName, workerID)
	return err
}

// CleanupExpiredSystemLocks removes expired system locks.
func (s *PostgresStorage) CleanupExpiredSystemLocks(ctx context.Context) error {
	conn := s.getConn(ctx)
	_, err := conn.ExecContext(ctx, `
		DELETE FROM system_locks WHERE lock_expires_at < NOW()
	`)
	return err
}

// ========================================
// History Archive Manager
// ========================================

// ArchiveHistory moves all history events for an instance to the archive table.
func (s *PostgresStorage) ArchiveHistory(ctx context.Context, instanceID string) error {
	conn := s.getConn(ctx)

	// Copy to archive
	_, err := conn.ExecContext(ctx, `
		INSERT INTO workflow_history_archive (instance_id, activity_id, event_type, event_data, event_data_binary, data_type, created_at)
		SELECT instance_id, activity_id, event_type, event_data, event_data_binary, data_type, created_at
		FROM workflow_history
		WHERE instance_id = $1
		ORDER BY id
	`, instanceID)
	if err != nil {
		return err
	}

	// Delete from original
	_, err = conn.ExecContext(ctx, `
		DELETE FROM workflow_history WHERE instance_id = $1
	`, instanceID)
	return err
}

// GetArchivedHistory retrieves archived history events for an instance.
func (s *PostgresStorage) GetArchivedHistory(ctx context.Context, instanceID string) ([]*ArchivedHistoryEvent, error) {
	conn := s.getConn(ctx)
	rows, err := conn.QueryContext(ctx, `
		SELECT id, instance_id, activity_id, event_type, event_data, event_data_binary, data_type, created_at, archived_at
		FROM workflow_history_archive
		WHERE instance_id = $1
		ORDER BY id ASC
	`, instanceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []*ArchivedHistoryEvent
	for rows.Next() {
		var e ArchivedHistoryEvent
		var eventData sql.NullString
		var originalCreatedAt sql.NullTime
		err := rows.Scan(&e.ID, &e.InstanceID, &e.ActivityID, &e.EventType, &eventData, &e.EventDataBinary, &e.DataType, &originalCreatedAt, &e.ArchivedAt)
		if err != nil {
			return nil, err
		}
		if eventData.Valid {
			e.EventData = []byte(eventData.String)
		}
		if originalCreatedAt.Valid {
			e.OriginalCreatedAt = originalCreatedAt.Time
		}
		events = append(events, &e)
	}
	return events, rows.Err()
}

// CleanupInstanceSubscriptions removes all subscriptions for an instance.
// Note: workflow_event_subscriptions was removed in schema unification;
// events now use channel subscriptions.
func (s *PostgresStorage) CleanupInstanceSubscriptions(ctx context.Context, instanceID string) error {
	conn := s.getConn(ctx)

	// Remove timer subscriptions
	_, err := conn.ExecContext(ctx, `DELETE FROM workflow_timer_subscriptions WHERE instance_id = $1`, instanceID)
	if err != nil {
		return fmt.Errorf("failed to delete timer subscriptions: %w", err)
	}

	// Remove channel subscriptions (includes event subscriptions since WaitEvent uses channels)
	_, err = conn.ExecContext(ctx, `DELETE FROM channel_subscriptions WHERE instance_id = $1`, instanceID)
	if err != nil {
		return fmt.Errorf("failed to delete channel subscriptions: %w", err)
	}

	// Remove group memberships
	_, err = conn.ExecContext(ctx, `DELETE FROM workflow_group_memberships WHERE instance_id = $1`, instanceID)
	if err != nil {
		return fmt.Errorf("failed to delete group memberships: %w", err)
	}

	return nil
}

// ========================================
// Actor Registry
// ========================================

// RegisterActorName binds name to instanceID. Registering a name the
// instance already holds succeeds (SEMANTICS §6: registration is
// idempotent); a name bound to another instance answers ErrActorNameTaken.
func (s *PostgresStorage) RegisterActorName(ctx context.Context, name, instanceID, framework string) error {
	conn := s.getConn(ctx)
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO actor_names (name, instance_id, framework) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO NOTHING
	`, name, instanceID, framework); err != nil {
		return err
	}
	var holder string
	err := conn.QueryRowContext(ctx, `SELECT instance_id FROM actor_names WHERE name = $1`, name).Scan(&holder)
	if err != nil {
		return err
	}
	if holder != instanceID {
		return fmt.Errorf("%w: %q is bound to %s", ErrActorNameTaken, name, holder)
	}
	return nil
}

func (s *PostgresStorage) UnregisterActorName(ctx context.Context, name string) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `DELETE FROM actor_names WHERE name = $1`, name)
	return err
}

func (s *PostgresStorage) UnregisterOwnActorName(ctx context.Context, name, owner string) error {
	return deleteOwned(ctx, s.getConn(ctx), s.driver.Placeholder, "actor_names", "name", "instance_id", name, owner)
}

func (s *PostgresStorage) RevokeOwnCapability(ctx context.Context, capabilityID, owner string) error {
	return deleteOwned(ctx, s.getConn(ctx), s.driver.Placeholder, "actor_capabilities", "id", "granted_by", capabilityID, owner)
}

func (s *PostgresStorage) WhereisActor(ctx context.Context, name string) (string, error) {
	var id string
	err := s.getConn(ctx).QueryRowContext(ctx, `
		SELECT instance_id FROM actor_names WHERE name = $1
	`, name).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

func (s *PostgresStorage) MonitorActor(ctx context.Context, watcherInstanceID, targetInstanceID, channel string) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		INSERT INTO actor_monitors (watcher_instance_id, target_instance_id, channel)
		VALUES ($1, $2, $3)
		ON CONFLICT (watcher_instance_id, target_instance_id) DO NOTHING
	`, watcherInstanceID, targetInstanceID, channel)
	return err
}

func (s *PostgresStorage) UnmonitorActor(ctx context.Context, watcherInstanceID, targetInstanceID string) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		DELETE FROM actor_monitors WHERE watcher_instance_id = $1 AND target_instance_id = $2
	`, watcherInstanceID, targetInstanceID)
	return err
}

func (s *PostgresStorage) EmitActorDownForTerminated(ctx context.Context) (int, error) {
	begin := func(ctx context.Context) (*sql.Tx, error) { return s.db.BeginTx(ctx, nil) }
	return emitActorDown(ctx, s.driver, s.db, begin, s.lockChannel)
}

// EmitActorDownForTarget emits the DOWNs of one target that has just ended.
func (s *PostgresStorage) EmitActorDownForTarget(ctx context.Context, targetInstanceID string) ([]*ChannelMessage, error) {
	begin := func(ctx context.Context) (*sql.Tx, error) { return s.db.BeginTx(ctx, nil) }
	return emitActorDownForTarget(ctx, s.driver, s.db, begin, s.lockChannel, targetInstanceID)
}

// ListLinkedTargets lists linked children of terminal watchers that can still be cancelled.
func (s *PostgresStorage) ListLinkedTargets(ctx context.Context, watcherInstanceID string, limit int) ([]MonitorLink, error) {
	return listLinkedTargets(ctx, s.getConn(ctx), s.driver.Placeholder, watcherInstanceID, limit)
}

// ========================================
// Capability Manager
// ========================================

func (s *PostgresStorage) GrantCapability(ctx context.Context, capability *ActorCapability) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		INSERT INTO actor_capabilities (id, kind, target, secret_hash, granted_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, capability.ID, capability.Kind, capability.Target, capability.SecretHash, capability.GrantedBy,
		expiryParam(capability.ExpiresAt))
	return err
}

func (s *PostgresStorage) RevokeCapability(ctx context.Context, capabilityID string) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		DELETE FROM actor_capabilities WHERE id = $1
	`, capabilityID)
	return err
}

func (s *PostgresStorage) HasCapabilityGrants(ctx context.Context, kind, target string) (bool, error) {
	conn := s.getConn(ctx)
	var count int
	err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM actor_capabilities WHERE kind = $1 AND target = $2", kind, target).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *PostgresStorage) CheckCapability(ctx context.Context, kind, target, secretHash string) (bool, error) {
	var expiresAt any
	err := s.getConn(ctx).QueryRowContext(ctx, `
		SELECT expires_at FROM actor_capabilities
		WHERE kind = $1 AND target = $2 AND secret_hash = $3
	`, kind, target, secretHash).Scan(&expiresAt)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if expiresAt == nil {
		return true, nil
	}
	return canonicalTSFrom(expiresAt) > canonicalTS(time.Now()), nil
}

func (s *PostgresStorage) PutBlob(ctx context.Context, hash string, data []byte, createdBy string) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		INSERT INTO payload_blobs (hash, data, size_bytes, created_by)
		VALUES ($1, $2, $3, $4) ON CONFLICT (hash) DO NOTHING`, hash, data, len(data), createdBy)
	return err
}

func (s *PostgresStorage) GetBlob(ctx context.Context, hash string) ([]byte, error) {
	var data []byte
	err := s.getConn(ctx).QueryRowContext(ctx,
		`SELECT data FROM payload_blobs WHERE hash = $1`, hash).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *PostgresStorage) FSGet(ctx context.Context, path string) (*FSObject, error) {
	var obj FSObject
	err := s.getConn(ctx).QueryRowContext(ctx,
		`SELECT path, COALESCE(owner, ''), data, version FROM actor_fs WHERE path = $1`,
		path).Scan(&obj.Path, &obj.Owner, &obj.Data, &obj.Version)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &obj, nil
}

func (s *PostgresStorage) FSPut(ctx context.Context, path string, data []byte, owner string, expectedVersion int64) error {
	var res sql.Result
	var err error
	now := time.Now().UTC()
	if expectedVersion == 0 {
		// ON CONFLICT instead of catching 23505: a unique violation would
		// abort the caller's transaction (FS calls run inside activities),
		// while a skipped insert leaves it usable after ErrFSConflict.
		res, err = s.getConn(ctx).ExecContext(ctx, `
			INSERT INTO actor_fs (path, owner, data, version, created_at, updated_at)
			VALUES ($1, $2, $3, 1, $4, $4)
			ON CONFLICT (path) DO NOTHING`,
			path, owner, data, now)
	} else {
		res, err = s.getConn(ctx).ExecContext(ctx, `
			UPDATE actor_fs SET data = $1, owner = $2, version = version + 1, updated_at = $3
			WHERE path = $4 AND version = $5`,
			data, owner, now, path, expectedVersion)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrFSConflict
	}
	return nil
}

func (s *PostgresStorage) FSDelete(ctx context.Context, path string, expectedVersion int64) error {
	var res sql.Result
	var err error
	if expectedVersion == 0 {
		res, err = s.getConn(ctx).ExecContext(ctx,
			`DELETE FROM actor_fs WHERE path = $1`, path)
	} else {
		res, err = s.getConn(ctx).ExecContext(ctx,
			`DELETE FROM actor_fs WHERE path = $1 AND version = $2`, path, expectedVersion)
	}
	if err != nil {
		return err
	}
	if expectedVersion == 0 {
		return nil
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrFSConflict
	}
	return nil
}

func (s *PostgresStorage) FSList(ctx context.Context, prefix string) ([]*FSObject, error) {
	return s.fsList(ctx, prefix, false)
}

func (s *PostgresStorage) FSListData(ctx context.Context, prefix string) ([]*FSObject, error) {
	return s.fsList(ctx, prefix, true)
}

func (s *PostgresStorage) fsList(ctx context.Context, prefix string, withData bool) ([]*FSObject, error) {
	data := "NULL"
	if withData {
		data = "data"
	}
	rows, err := s.getConn(ctx).QueryContext(ctx,
		`SELECT path, COALESCE(owner, ''), `+data+`, version FROM actor_fs
			WHERE path LIKE $1 ESCAPE '\' ORDER BY path`,
		likeEscape(prefix)+"%")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var objs []*FSObject
	for rows.Next() {
		var obj FSObject
		if err := rows.Scan(&obj.Path, &obj.Owner, &obj.Data, &obj.Version); err != nil {
			return nil, err
		}
		objs = append(objs, &obj)
	}
	return objs, rows.Err()
}

func (s *PostgresStorage) GetBlobInfo(ctx context.Context, hash string) (*BlobInfo, error) {
	var info BlobInfo
	var rawCreatedAt any
	err := s.getConn(ctx).QueryRowContext(ctx,
		`SELECT hash, size_bytes, COALESCE(created_by, ''), created_at FROM payload_blobs WHERE hash = $1`,
		hash).Scan(&info.Hash, &info.SizeBytes, &info.CreatedBy, &rawCreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info.CreatedAt = canonicalTSFrom(rawCreatedAt)
	return &info, nil
}

func (s *PostgresStorage) DeleteExpiredCapabilities(ctx context.Context) (int64, error) {
	res, err := s.getConn(ctx).ExecContext(ctx, `
		DELETE FROM actor_capabilities c
		WHERE c.expires_at IS NOT NULL AND c.expires_at <= $1
		  AND EXISTS (
			SELECT 1 FROM actor_capabilities o
			WHERE o.kind = c.kind AND o.target = c.target AND o.id <> c.id
			  AND (o.expires_at IS NULL OR o.expires_at > $1
			       OR o.created_at > c.created_at
			       OR (o.created_at = c.created_at AND o.id > c.id)))`,
		canonicalTS(time.Now()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *PostgresStorage) PostTask(ctx context.Context, task *ActorTask) error {
	_, err := s.getConn(ctx).ExecContext(ctx, `
		INSERT INTO actor_tasks (id, channel, data, state)
		VALUES ($1, $2, $3, 'open')`,
		task.ID, task.Channel, string(task.Data))
	if err != nil {
		return err
	}
	return s.publishTaskNotice(ctx, task.Channel, taskPostedNotice(task.ID, task.Channel))
}

// publishTaskNotice appends an event to the channel's task-event stream
// ({channel}:tasks), under the stream's insert lock. It joins an enclosing
// transaction when present.
func (s *PostgresStorage) publishTaskNotice(ctx context.Context, channel, dataJSON string) error {
	msgID := "task-notice-" + uuid.New().String()
	notices := channel + ":tasks"
	return s.insertOnChannel(ctx, notices, func(conn Executor) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO channel_messages (channel, data, message_id, data_type)
			VALUES ($1, $2, $3, 'json')`,
			notices, dataJSON, msgID)
		return err
	})
}

func (s *PostgresStorage) GetTask(ctx context.Context, taskID string) (*ActorTask, error) {
	var t ActorTask
	var result sql.NullString
	err := s.getConn(ctx).QueryRowContext(ctx, `
		SELECT id, channel, COALESCE(data, ''), state,
			COALESCE(claimed_by, ''), COALESCE(result, ''), attempts
		FROM actor_tasks WHERE id = $1`, taskID).Scan(
		&t.ID, &t.Channel, &t.Data, &t.State, &t.ClaimedBy, &result, &t.Attempts)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.Result = []byte(result.String)
	return &t, nil
}

func (s *PostgresStorage) ClaimTask(ctx context.Context, channel, claimant string) (*ActorTask, error) {
	conn := s.getConn(ctx)
	// One statement picks the oldest open task that no other claim holds
	// and claims it (SEMANTICS §4). The pick locks its row until the
	// transaction ends, so concurrent claims take different tasks instead of
	// waiting for one another's rows (they still commit one at a time: the
	// notice takes the insert lock of its channel). The state guard keeps
	// the claim conditional (spec/TaskClaim.tla).
	now := time.Now().UTC()
	var id string
	err := conn.QueryRowContext(ctx, `
		WITH pick AS (
			SELECT id FROM actor_tasks
			WHERE channel = $1 AND state = 'open'
			ORDER BY created_at, id LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE actor_tasks t SET state = 'claimed', claimed_by = $2, claimed_at = $3,
			attempts = t.attempts + 1, updated_at = $4
		FROM pick WHERE t.id = pick.id AND t.state = 'open'
		RETURNING t.id`, channel, claimant, now, now).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil // no open task, or every one is held by a claim in progress
	}
	if err != nil {
		return nil, err
	}
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, fmt.Errorf("claimed task %s vanished", id)
	}
	if err := s.publishTaskNotice(ctx, channel, taskClaimedNotice(id, claimant)); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *PostgresStorage) CompleteTask(ctx context.Context, taskID, claimant string, result []byte, failed bool) error {
	state := "done"
	if failed {
		state = "failed"
	}
	res, err := s.getConn(ctx).ExecContext(ctx, `
		UPDATE actor_tasks SET state = $1, result = $2, updated_at = $3
		WHERE id = $4 AND claimed_by = $5 AND state = 'claimed'`,
		state, string(result), time.Now().UTC(), taskID, claimant)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if n == 0 {
		if task == nil {
			return ErrTaskNotFound
		}
		if task.ClaimedBy == claimant && task.State == state {
			return nil // already settled by this claimant: a re-executed step
		}
		return ErrTaskConflict
	}
	return s.publishTaskNotice(ctx, task.Channel, taskStateNotice(taskID, state))
}

func (s *PostgresStorage) ReclaimStaleTasks(ctx context.Context, maxAge time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-maxAge)
	res, err := s.getConn(ctx).ExecContext(ctx, `
		UPDATE actor_tasks SET state = 'open', claimed_by = NULL,
			claimed_at = NULL, updated_at = $1
		WHERE state = 'claimed' AND claimed_at < $2`,
		time.Now().UTC(), cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *PostgresStorage) ListTasks(ctx context.Context, channel, state string) ([]*ActorTask, error) {
	query := `SELECT id, channel, COALESCE(data, ''), state,
		COALESCE(claimed_by, ''), COALESCE(result, ''), attempts
		FROM actor_tasks WHERE channel = $1`
	args := []any{channel}
	if state != "" {
		query += ` AND state = $2`
		args = append(args, state)
	}
	query += ` ORDER BY created_at, id`
	rows, err := s.getConn(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []*ActorTask
	for rows.Next() {
		var t ActorTask
		if err := rows.Scan(&t.ID, &t.Channel, &t.Data, &t.State, &t.ClaimedBy, &t.Result, &t.Attempts); err != nil {
			return nil, err
		}
		tasks = append(tasks, &t)
	}
	return tasks, rows.Err()
}

func (s *PostgresStorage) ChannelMessagesSince(ctx context.Context, channel, messageID string) ([]*ChannelMessage, error) {
	if messageID == "" {
		return s.ChannelMessagesAfter(ctx, channel, 0)
	}
	var cursor int64
	err := s.getConn(ctx).QueryRowContext(ctx,
		`SELECT id FROM channel_messages WHERE channel = $1 AND message_id = $2`, channel, messageID).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s on %s", ErrCursorNotFound, messageID, channel)
	}
	if err != nil {
		return nil, err
	}
	return s.ChannelMessagesAfter(ctx, channel, cursor)
}

func (s *PostgresStorage) ChannelMessagesAfter(ctx context.Context, channel string, afterID int64) ([]*ChannelMessage, error) {
	rows, err := s.getConn(ctx).QueryContext(ctx, `
		SELECT id, channel, message_id, data_type, COALESCE(data, ''), data_binary, metadata, published_at
		FROM channel_messages
		WHERE channel = $1 AND id > $2
		ORDER BY id`,
		channel, afterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var msgs []*ChannelMessage
	for rows.Next() {
		var m ChannelMessage
		var pub any
		if err := rows.Scan(&m.ID, &m.Channel, &m.MessageID, &m.DataType,
			&m.Data, &m.DataBinary, &m.Metadata, &pub); err != nil {
			return nil, err
		}
		switch v := pub.(type) {
		case time.Time:
			m.PublishedAt = v
		case string:
			if t, err := time.Parse("2006-01-02 15:04:05", v); err == nil {
				m.PublishedAt = t
			}
		case []byte:
			if t, err := time.Parse("2006-01-02 15:04:05", string(v)); err == nil {
				m.PublishedAt = t
			}
		}
		msgs = append(msgs, &m)
	}
	return msgs, rows.Err()
}
