package storage

import (
	"context"
	"errors"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	sqlite3 "modernc.org/sqlite"
)

// sqliteBusy is SQLITE_BUSY (5), the primary code of SQLITE_BUSY_SNAPSHOT
// (517) and the other extended busy codes.
const sqliteBusy = 5

// pgDeadlockDetected is PostgreSQL's deadlock_detected (SQLSTATE 40P01).
const pgDeadlockDetected = "40P01"

// mysqlLockDeadlock is MySQL's ER_LOCK_DEADLOCK (1213).
const mysqlLockDeadlock = 1213

// IsWriteConflict reports whether err ended its transaction in a lost race
// for a lock. Waiting inside the transaction cannot help: it can only be
// rolled back and run again from the start, in a new transaction.
//
// SQLite: SQLITE_BUSY or one of its extended codes. A deferred transaction
// that reads before it writes, such as an activity whose body reads first
// (FSRead, a query through ctx.Session()), holds a read snapshot when it
// first writes. In WAL mode that write fails at once, without the busy
// timeout: with SQLITE_BUSY while another connection holds the write lock,
// and with SQLITE_BUSY_SNAPSHOT once another connection has committed since
// the snapshot.
//
// PostgreSQL and MySQL: the database chose the transaction as the victim of
// a deadlock (40P01, 1213) and aborted it (MySQL rolls it back). Inserts into
// channel_messages take their channel's insert lock until commit (see
// channel_lock.go), so a transaction that publishes to two channels deadlocks
// with one that publishes to them in the other order. Run again, the victim
// waits for the other one's commit instead.
func IsWriteConflict(err error) bool {
	var sqErr *sqlite3.Error
	if errors.As(err, &sqErr) {
		return sqErr.Code()&0xff == sqliteBusy
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgDeadlockDetected
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		return myErr.Number == mysqlLockDeadlock
	}
	return false
}

// EndOnConflict ends the transaction of ctx when err, the error of a
// statement the kernel ran in it, is a write conflict (IsWriteConflict), and
// returns err. The database has given the transaction up already:
// PostgreSQL aborted it, and MySQL rolled it back, after which a statement
// on its connection would commit on its own. Rolled back here as well, the
// transaction refuses every later statement (sql.ErrTxDone, the caller's own
// SQL too), its commit returns err without running the post-commit
// callbacks, and TransactionConflict reports err: an activity attempt whose
// body went on without returning the error runs again in a new transaction,
// instead of recording a result for a transaction that is gone.
func EndOnConflict(ctx context.Context, err error) error {
	if err == nil || !IsWriteConflict(err) {
		return err
	}
	if state, ok := ctx.Value(txKey{}).(*txState); ok && state.conflict == nil {
		state.conflict = err
		_ = state.tx.Rollback()
	}
	return err
}

// TransactionConflict is the write conflict that ended the transaction of
// ctx (EndOnConflict), or nil.
func TransactionConflict(ctx context.Context) error {
	if state, ok := ctx.Value(txKey{}).(*txState); ok {
		return state.conflict
	}
	return nil
}
