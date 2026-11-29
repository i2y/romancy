package storage

import (
	"context"
	"database/sql"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// Channel insert locks (SEMANTICS §3).
//
// channel_messages.id is assigned when a row is inserted, and transactions
// commit in any order. Readers move a position over the ids of a channel: a
// delivery cursor (a broadcast subscription, the direct-channel mailbox), the
// cursor a subscription starts at (the channel's MAX(id)), the row id a
// ReadChannelAfter caller keeps. Were transaction A to take id 5 and B id 6
// on one channel, B to commit, a reader to deliver 6 and move its cursor to
// 6, and A to commit then, 5 would never be delivered.
//
// So every insert into channel_messages first takes its channel's insert lock
// in its transaction, and keeps it until the transaction commits or rolls
// back; an insert outside a transaction runs in a short transaction of its
// own. An inserter takes an id of a channel only after every earlier
// inserter of the channel has ended, ids are assigned in increasing order
// (SERIAL with its sequence's default CACHE 1, AUTO_INCREMENT), and
// PostgreSQL and InnoDB make a commit visible before they release its locks:
// what a reader sees of a channel is a prefix of its ids, and a position
// never passes an id that commits later. A receive that reads two channels
// (WaitEvent) keeps a position per channel, so the lock of each channel is
// enough. Readers take no lock.
//
//   - PostgreSQL: pgChannelLock, a transaction-scoped advisory lock. The
//     server computes the key from the channel name, so edda and shikibu take
//     the same lock with the same SQL.
//   - MySQL: mysqlChannelLock, the exclusive lock on the channel's row of
//     channel_publish_locks. MySQL has no transaction-scoped advisory lock:
//     GET_LOCK belongs to the session and would stay held on a pooled
//     connection after the transaction ends.
//   - SQLite: none. One connection writes at a time and keeps the write lock
//     until it commits, so the ids of every channel commit in order.
//
// Publishers to one channel wait for each other's commits, so a transaction
// that publishes keeps its channels locked until it ends. A transaction that
// publishes to two channels can deadlock with one that publishes to them in
// the other order: the database aborts one (IsWriteConflict), and an
// activity attempt that it aborts runs again in a new transaction. A step
// (workflow-level Publish, SendTo, PostTask) that it aborts ends the run,
// which a later run replays.
//
// Cost: an insert in a transaction makes one round trip more (the lock); an
// insert outside one makes three more (BEGIN, the lock, COMMIT). Inserts
// into one channel commit one at a time, so their rate is bounded by the
// time from the lock to the end of the commit; inserts into different
// channels do not wait for each other.

// pgChannelLock takes the insert lock of channel $1 on PostgreSQL, until the
// transaction ends.
const pgChannelLock = `SELECT pg_advisory_xact_lock(hashtextextended('durax:channel:' || $1::text, 0))`

// mysqlChannelLock takes the insert lock of channel ? on MySQL: the
// exclusive lock on its row of channel_publish_locks, which it inserts when
// there is none. InnoDB keeps it until the transaction ends. A row may be
// deleted at any time (CleanupOldChannelMessages): the delete waits for the
// transaction holding the row, and the next inserter creates it again.
const mysqlChannelLock = `INSERT INTO channel_publish_locks (channel) VALUES (?) ON DUPLICATE KEY UPDATE channel = channel`

// lockChannelFunc takes the insert lock of channel in the transaction that
// conn runs on.
type lockChannelFunc func(ctx context.Context, conn Executor, channel string) error

// noChannelLock is SQLite's lockChannelFunc.
func noChannelLock(context.Context, Executor, string) error { return nil }

// downSweepBatch is how many monitors one transaction of the DOWN sweep
// consumes. Each DOWN takes the insert lock of its channel, and PostgreSQL
// keeps advisory locks in a shared table of fixed size
// (max_locks_per_transaction × max_connections, 6400 by default): a sweep of
// thousands of watchers in one transaction would run out of it, and fail on
// every sweep after.
const downSweepBatch = 100

// downSweepMaxBatches bounds one sweep; the next one continues.
const downSweepMaxBatches = 100

// emitActorDown is EmitActorDownForTerminated for every dialect: it sends a
// DOWN for each monitor of a terminated target, downSweepBatch monitors per
// transaction (begin), freeing the target's names in the same transaction,
// and then frees the names of the terminated instances nobody monitored.
// lock takes a DOWN channel's insert lock before its message is inserted.
func emitActorDown(ctx context.Context, d Driver, db *sql.DB,
	begin func(context.Context) (*sql.Tx, error), lock lockChannelFunc,
) (int, error) {
	emitted := 0
	for range downSweepMaxBatches {
		msgs, full, err := emitActorDownBatch(ctx, d, begin, lock, "")
		emitted += len(msgs)
		if err != nil {
			return emitted, err
		}
		if !full {
			break
		}
	}
	// A terminated actor's names are freed whether or not anyone monitored it.
	if _, err := db.ExecContext(ctx, `
		DELETE FROM actor_names WHERE instance_id IN (
			SELECT instance_id FROM workflow_instances WHERE status IN `+terminalStatusList+`)`); err != nil {
		return emitted, err
	}
	return emitted, nil
}

// emitActorDownForTarget is emitActorDown restricted to one terminated
// target. It answers the DOWN messages it published so the caller can wake
// their waiters at once instead of leaving them to the requeue sweep.
func emitActorDownForTarget(ctx context.Context, d Driver, db *sql.DB,
	begin func(context.Context) (*sql.Tx, error), lock lockChannelFunc, targetInstanceID string,
) ([]*ChannelMessage, error) {
	var status string
	err := db.QueryRowContext(ctx, `SELECT status FROM workflow_instances WHERE instance_id = `+d.Placeholder(1), targetInstanceID).Scan(&status)
	if err == sql.ErrNoRows || (err == nil && !IsTerminalStatus(WorkflowStatus(status))) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var out []*ChannelMessage
	for {
		msgs, full, err := emitActorDownBatch(ctx, d, begin, lock, targetInstanceID)
		out = append(out, msgs...)
		if err != nil {
			return out, err
		}
		if !full {
			break
		}
	}
	// The target's names are freed even when nobody monitored it. When it had
	// monitors the first batch already did so; this delete is then a no-op.
	if _, err := db.ExecContext(ctx, `DELETE FROM actor_names WHERE instance_id = `+d.Placeholder(1), targetInstanceID); err != nil {
		return out, err
	}
	return out, nil
}

// emitActorDownBatch consumes up to downSweepBatch monitors of terminated
// targets in one transaction, each with its DOWN. targetInstanceID restricts
// it to one target; "" means every terminated target. full reports that it
// found a whole batch, so more may wait.
func emitActorDownBatch(ctx context.Context, d Driver,
	begin func(context.Context) (*sql.Tx, error), lock lockChannelFunc, targetInstanceID string,
) (messages []*ChannelMessage, full bool, err error) {
	tx, err := begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// The oldest monitors first: overlapping sweeps take the monitors, and
	// the channel locks after them, in the same order.
	query := `
		SELECT m.id, m.target_instance_id, m.channel, w.status
		FROM actor_monitors m
		JOIN workflow_instances w ON w.instance_id = m.target_instance_id
		WHERE w.status IN ` + terminalStatusList
	args := []any{}
	if targetInstanceID != "" {
		query += ` AND m.target_instance_id = ` + d.Placeholder(1)
		args = append(args, targetInstanceID)
	}
	query += `
		ORDER BY m.id
		LIMIT ` + strconv.Itoa(downSweepBatch)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	type monitorRow struct {
		id       int64
		targetID string
		channel  string
		status   string
	}
	var monitors []monitorRow
	for rows.Next() {
		var m monitorRow
		if err := rows.Scan(&m.id, &m.targetID, &m.channel, &m.status); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		monitors = append(monitors, m)
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}

	for _, m := range monitors {
		// Consume the monitor first: of two overlapping emitters only the one
		// whose delete takes the row emits the DOWN.
		res, err := tx.ExecContext(ctx, `DELETE FROM actor_monitors WHERE id = `+d.Placeholder(1), m.id)
		if err != nil {
			return nil, false, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, false, err
		} else if n == 0 {
			continue
		}
		if err := lock(ctx, tx, m.channel); err != nil {
			return nil, false, err
		}
		msg, err := insertDownMessage(ctx, d, tx, m.channel, m.targetID, m.status)
		if err != nil {
			return nil, false, err
		}
		messages = append(messages, msg)
	}
	// A watcher that sees a DOWN finds the target's names free (a restarted
	// child registers the name again): they are freed with the first batch
	// that sends a DOWN for the target, and the status is absorbing.
	targets := make([]string, 0, len(monitors))
	for _, m := range monitors {
		targets = append(targets, m.targetID)
	}
	slices.Sort(targets)
	for _, target := range slices.Compact(targets) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM actor_names WHERE instance_id = `+d.Placeholder(1), target); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return messages, len(monitors) == downSweepBatch, nil
}

// insertDownMessage inserts one DOWN under the channel lock its caller
// already took, and returns the stored message with its row id (PostgreSQL
// answers the id with RETURNING; SQLite and MySQL as the last insert id).
func insertDownMessage(ctx context.Context, d Driver, tx *sql.Tx, channel, target, status string) (*ChannelMessage, error) {
	payload := downPayload(target, status)
	msg := &ChannelMessage{
		Channel:   channel,
		MessageID: "down-" + uuid.New().String(),
		DataType:  DataTypeJSON,
		Data:      []byte(payload),
	}
	insert := `
		INSERT INTO channel_messages (channel, data, message_id, data_type)
		VALUES (` + d.Placeholder(1) + `, ` + d.Placeholder(2) + `, ` + d.Placeholder(3) + `, 'json')`
	if d.DriverName() == "postgres" {
		err := tx.QueryRowContext(ctx, insert+` RETURNING id`, channel, payload, msg.MessageID).Scan(&msg.ID)
		return msg, err
	}
	res, err := tx.ExecContext(ctx, insert, channel, payload, msg.MessageID)
	if err != nil {
		return nil, err
	}
	if msg.ID, err = res.LastInsertId(); err != nil {
		return nil, err
	}
	return msg, nil
}
