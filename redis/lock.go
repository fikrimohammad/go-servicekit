package redis

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// releaseScript deletes the key only while it still holds this holder's token,
// so a holder whose lock expired cannot delete a lock someone else now owns.
var releaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// Lock is a distributed lock on a single Redis key, held until [Lock.Release]
// is called or its TTL expires. Obtain it with [Obtain]. A Lock is safe for
// concurrent use.
//
// The lock is a single-instance lock (SET NX with a random token), not
// Redlock: a failover that loses the key can let two holders run at once.
type Lock struct {
	client redis.UniversalClient
	key    string
	token  string
}

// Obtain tries once to acquire the lock at key with the given ttl. It does not
// wait or retry: it returns [ErrNotObtained] when another holder owns the key.
// ttl must be positive; the key expires after ttl even if Release is never
// called.
func Obtain(ctx context.Context, client redis.UniversalClient, key string, ttl time.Duration) (*Lock, error) {
	if ttl <= 0 {
		return nil, errors.New("redis: lock ttl must be positive")
	}
	token := rand.Text()
	ok, err := client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotObtained
	}
	return &Lock{client: client, key: key, token: token}, nil
}

// Key returns the Redis key the lock is held on.
func (l *Lock) Key() string { return l.key }

// Release deletes the lock if this holder still owns it. It returns
// [ErrLockNotHeld] when the lock already expired or another holder took it,
// which means the critical section may have overlapped with another holder.
func (l *Lock) Release(ctx context.Context) error {
	n, err := releaseScript.Run(ctx, l.client, []string{l.key}, l.token).Int64()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLockNotHeld
	}
	return nil
}
