package redis

import (
	"errors"
	"testing"
	"time"
)

func TestAcquire(t *testing.T) {
	m, cli := newClient(t)
	ctx := t.Context()

	l, err := Acquire(ctx, cli, "lock:a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got, _ := m.Get("lock:a"); got != l.Token() {
		t.Errorf("stored value = %q, want token %q", got, l.Token())
	}
	if ttl := m.TTL("lock:a"); ttl != time.Minute {
		t.Errorf("TTL = %v, want %v", ttl, time.Minute)
	}
	if l.Key() != "lock:a" {
		t.Errorf("Key = %q, want %q", l.Key(), "lock:a")
	}

	if _, err := Acquire(ctx, cli, "lock:a", time.Minute); !errors.Is(err, ErrLockHeld) {
		t.Errorf("second Acquire err = %v, want ErrLockHeld", err)
	}
}

func TestAcquire_InvalidTTL(t *testing.T) {
	_, cli := newClient(t)
	for _, ttl := range []time.Duration{0, -time.Second} {
		if _, err := Acquire(t.Context(), cli, "lock:a", ttl); !errors.Is(err, errLockTTL) {
			t.Errorf("Acquire(ttl=%v) err = %v, want errLockTTL", ttl, err)
		}
	}
}

func TestLock_Release(t *testing.T) {
	m, cli := newClient(t)
	ctx := t.Context()

	l, err := Acquire(ctx, cli, "lock:a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if m.Exists("lock:a") {
		t.Error("lock key still exists after Release")
	}
	if err := l.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("second Release err = %v, want ErrLockNotHeld", err)
	}
	if _, err := Acquire(ctx, cli, "lock:a", time.Minute); err != nil {
		t.Errorf("Acquire after Release: %v", err)
	}
}

// TestLock_Release_AfterExpiry checks that a holder whose lock expired cannot
// delete the lock a second holder acquired.
func TestLock_Release_AfterExpiry(t *testing.T) {
	m, cli := newClient(t)
	ctx := t.Context()

	first, err := Acquire(ctx, cli, "lock:a", time.Second)
	if err != nil {
		t.Fatalf("Acquire first: %v", err)
	}
	m.FastForward(2 * time.Second)

	second, err := Acquire(ctx, cli, "lock:a", time.Minute)
	if err != nil {
		t.Fatalf("Acquire second: %v", err)
	}
	if err := first.Release(ctx); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("stale Release err = %v, want ErrLockNotHeld", err)
	}
	if got, _ := m.Get("lock:a"); got != second.Token() {
		t.Errorf("stored value = %q, want second token %q", got, second.Token())
	}
	if err := second.Release(ctx); err != nil {
		t.Errorf("second Release: %v", err)
	}
}
