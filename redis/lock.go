package redis

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// errLockTTL is returned by Acquire for a non-positive TTL, which would make
// the lock live forever.
var errLockTTL = errors.New("redis: lock ttl must be positive")

// releaseScript deletes KEYS[1] only if it still holds this holder's token, so
// a holder whose lock expired cannot delete a lock another holder acquired.
var releaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// Lock is a distributed lock acquired by [Acquire]. Its zero value is not
// usable. A Lock is safe for concurrent use.
type Lock struct {
	client redis.Cmdable
	key    string
	token  string
}

// Acquire takes the lock named key for ttl with SET NX PX, storing a random
// token that identifies this holder. It returns [ErrLockHeld] when another
// holder owns the lock, and an error when ttl is not positive.
//
// The lock expires after ttl even if never released, so ttl must exceed the
// work it guards. The client is typically the one returned by [New]; ctx
// bounds the round trip.
func Acquire(ctx context.Context, client redis.Cmdable, key string, ttl time.Duration) (*Lock, error) {
	if ttl <= 0 {
		return nil, errLockTTL
	}
	token := rand.Text()
	ok, err := client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrLockHeld
	}
	return &Lock{client: client, key: key, token: token}, nil
}

// Key returns the key the lock is stored under.
func (l *Lock) Key() string { return l.key }

// Token returns the random value that identifies this holder.
func (l *Lock) Token() string { return l.token }

// Release deletes the lock only if this holder still owns it, atomically in a
// Lua script. It returns [ErrLockNotHeld] when the lock expired or now belongs
// to another holder; the work it guarded may then have overlapped with
// another holder's. ctx bounds the round trip.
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
