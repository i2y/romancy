package storage

import (
	"context"
	"time"
)

// releaseTimeout bounds a lock release that outlives its caller's context.
const releaseTimeout = 10 * time.Second

// Detached returns a context with ctx's values but not its cancellation,
// bounded by the release timeout. It is for statements whose outcome the
// caller must see even when its own context ends: a lock it has to hand
// back. A statement cut short by a cancel can have committed, and the
// driver then reports the cancel, not the commit.
func Detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
}

// ReleaseLockDetached releases an instance lock on ctx's values but not on
// its cancellation. A run cancelled at shutdown, or a request whose client
// went away, still hands the lock back instead of leaving the instance
// leased until the lease expires. The release is bounded, so an unreachable
// database cannot hold the caller.
func ReleaseLockDetached(ctx context.Context, s Storage, instanceID, holder string) error {
	ctx, cancel := Detached(ctx)
	defer cancel()
	return s.ReleaseLock(ctx, instanceID, holder)
}

// AcquireLockOrRelease takes an instance lock for holder. When taking it
// returns an error, it releases holder's lock before returning: the caller
// may already hold the lock under holder (a batch claim, a lock taken with
// the instance), and an acquisition cut short by a cancel, as at shutdown,
// can have committed. The release matches only holder, so it changes
// nothing when the lock is not holder's.
func AcquireLockOrRelease(ctx context.Context, s Storage, instanceID, holder string, timeoutSec int) (bool, error) {
	acquired, err := s.TryAcquireLock(ctx, instanceID, holder, timeoutSec)
	if err != nil {
		_ = ReleaseLockDetached(ctx, s, instanceID, holder)
		return false, err
	}
	return acquired, nil
}
