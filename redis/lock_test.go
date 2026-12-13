package redis

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestObtain_Release(t *testing.T) {
	m, cli := newClient(t)
	ctx := t.Context()

	lock, err := Obtain(ctx, cli, "job:1", time.Minute)
	if err != nil {
		t.Fatalf("Obtain: %v", err)
	}
	if got := m.TTL("job:1"); got != time.Minute {
		t.Errorf("TTL = %v, want %v", got, time.Minute)
	}
	if lock.Key() != "job:1" {
		t.Errorf("Key = %q, want job:1", lock.Key())
	}

	if _, err := Obtain(ctx, cli, "job:1", time.Minute); !errors.Is(err, ErrNotObtained) {
		t.Errorf("second Obtain err = %v, want ErrNotObtained", err)
	}

	if err := lock.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if m.Exists("job:1") {
		t.Error("key still exists after Release")
	}
	if err := lock.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("second Release err = %v, want ErrLockNotHeld", err)
	}

	if _, err := Obtain(ctx, cli, "job:1", time.Minute); err != nil {
		t.Errorf("Obtain after Release: %v", err)
	}
}

func TestLock_Release_DoesNotDeleteOtherHoldersLock(t *testing.T) {
	m, cli := newClient(t)
	ctx := t.Context()

	stale, err := Obtain(ctx, cli, "job:1", time.Second)
	if err != nil {
		t.Fatalf("Obtain: %v", err)
	}
	m.FastForward(2 * time.Second)

	owner, err := Obtain(ctx, cli, "job:1", time.Minute)
	if err != nil {
		t.Fatalf("Obtain after expiry: %v", err)
	}

	if err := stale.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("stale Release err = %v, want ErrLockNotHeld", err)
	}
	if !m.Exists("job:1") {
		t.Fatal("stale Release deleted the new owner's lock")
	}
	if err := owner.Release(ctx); err != nil {
		t.Errorf("owner Release: %v", err)
	}
}

func TestObtain_Concurrent_SingleWinner(t *testing.T) {
	_, cli := newClient(t)
	ctx := t.Context()

	const n = 20
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)
	for range n {
		wg.Go(func() {
			_, err := Obtain(ctx, cli, "job:1", time.Minute)
			switch {
			case err == nil:
				mu.Lock()
				wins++
				mu.Unlock()
			case !errors.Is(err, ErrNotObtained):
				t.Errorf("Obtain: %v", err)
			}
		})
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("winners = %d, want 1", wins)
	}
}

func TestObtain_InvalidTTL(t *testing.T) {
	_, cli := newClient(t)
	for _, ttl := range []time.Duration{0, -time.Second} {
		if _, err := Obtain(t.Context(), cli, "job:1", ttl); err == nil {
			t.Errorf("Obtain(ttl=%v) err = nil, want error", ttl)
		}
	}
}

func TestObtain_RedisError(t *testing.T) {
	m, cli := newClient(t)
	m.SetError("boom")
	_, err := Obtain(t.Context(), cli, "job:1", time.Minute)
	if err == nil || errors.Is(err, ErrNotObtained) {
		t.Errorf("Obtain err = %v, want a Redis error", err)
	}
}
