package redis

import "errors"

var (
	// ErrLockHeld is returned by [Acquire] when another holder owns the lock.
	ErrLockHeld = errors.New("redis: lock held")

	// ErrLockNotHeld is returned by [Lock.Release] when the lock is no longer
	// owned by this holder: its TTL expired, and it may have been acquired by
	// another holder since.
	ErrLockNotHeld = errors.New("redis: lock not held")
)
