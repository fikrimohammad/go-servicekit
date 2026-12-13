package db

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// txMaxAttempts is how many times RunInTx runs fn before it gives up.
	txMaxAttempts = 5
	// txBackoffBase is the jitter ceiling before the first retry; it doubles
	// for each later retry.
	txBackoffBase = 10 * time.Millisecond
)

// RunInTx runs fn inside a transaction opened with d.Begin and commits it when
// fn returns nil. When fn returns an error or panics, the transaction is rolled
// back and the error is returned unchanged (the panic is re-raised).
//
// When fn or Commit fails with a serialization failure (SQLSTATE 40001:
// PostgreSQL's serialization_failure, or MySQL's deadlock error 1213), RunInTx
// rolls back, waits a random backoff, and runs fn again in a new transaction,
// up to 5 attempts in total. The final serialization failure is returned
// wrapped, so [errors.As] still finds the driver error. Because fn can run more
// than once, it must have no side effects outside the transaction.
//
// The transaction uses the server or session default isolation level. On
// PostgreSQL, fn can raise it by executing
// "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE" as its first statement.
//
// ctx is passed to Begin and fn. If ctx is done while waiting to retry, RunInTx
// returns the last serialization failure joined with ctx.Err().
func RunInTx(ctx context.Context, d DB, fn func(ctx context.Context, tx Tx) error) error {
	var err error
	for attempt := range txMaxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(err, ctx.Err())
			case <-time.After(txBackoff(attempt)):
			}
		}
		err = runTx(ctx, d, fn)
		if !isSerializationFailure(err) {
			return err
		}
	}
	return fmt.Errorf("db: transaction failed after %d attempts: %w", txMaxAttempts, err)
}

// runTx runs fn in one transaction and commits it when fn returns nil. The
// deferred Rollback also covers a panic in fn; after a successful Commit it is
// a no-op returning [sql.ErrTxDone].
func runTx(ctx context.Context, d DB, fn func(context.Context, Tx) error) error {
	tx, err := d.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// txBackoff returns the full-jitter delay before retry n (n >= 1): random in
// [0, txBackoffBase << (n-1)).
func txBackoff(n int) time.Duration {
	return rand.N(txBackoffBase << (n - 1)) //nolint:gosec // G404: jitter only spreads retries, it is not a secret, so math/rand is enough
}

// isSerializationFailure reports whether err is a driver error with SQLSTATE
// 40001, meaning the transaction can succeed if retried.
func isSerializationFailure(err error) bool {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pe.Code == "40001"
	}
	if me, ok := errors.AsType[*mysql.MySQLError](err); ok {
		return me.Number == 1213 // ER_LOCK_DEADLOCK
	}
	return false
}
