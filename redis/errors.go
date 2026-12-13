package redis

import "errors"

var (
	// ErrNotObtained is returned by [Obtain] when another holder already owns
	// the lock.
	ErrNotObtained = errors.New("redis: lock not obtained")

	// ErrLockNotHeld is returned by [Lock.Release] when the lock expired or
	// was taken by another holder; the key is left untouched.
	ErrLockNotHeld = errors.New("redis: lock not held")
)
