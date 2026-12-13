package db

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

const txDelete = "DELETE FROM t WHERE id = :id"

// deleteOne is a RunInTx callback that runs txDelete once and counts its calls.
func deleteOne(calls *int) func(context.Context, Tx) error {
	return func(ctx context.Context, tx Tx) error {
		*calls++
		_, err := tx.NamedExecContext(ctx, txDelete, map[string]any{"id": int64(1)})
		return err
	}
}

func TestRunInTx_Commits(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnResult(sqlmock.NewResult(0, 1))
	h.mock.ExpectCommit()

	var calls int
	if err := RunInTx(context.Background(), h.db, deleteOne(&calls)); err != nil {
		t.Errorf("RunInTx: %v", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_RetriesPostgresSerializationFailure(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnError(&pgconn.PgError{Code: "40001"})
	h.mock.ExpectRollback()
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnResult(sqlmock.NewResult(0, 1))
	h.mock.ExpectCommit()

	var calls int
	if err := RunInTx(context.Background(), h.db, deleteOne(&calls)); err != nil {
		t.Errorf("RunInTx: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_RetriesCommitSerializationFailure(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnResult(sqlmock.NewResult(0, 1))
	h.mock.ExpectCommit().WillReturnError(&pgconn.PgError{Code: "40001"})
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnResult(sqlmock.NewResult(0, 1))
	h.mock.ExpectCommit()

	var calls int
	if err := RunInTx(context.Background(), h.db, deleteOne(&calls)); err != nil {
		t.Errorf("RunInTx: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_RetriesMySQLDeadlock(t *testing.T) {
	h := setupDialect(t, mysqlDriver, "mysql")
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = ?").WillReturnError(&mysql.MySQLError{Number: 1213})
	h.mock.ExpectRollback()
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = ?").WillReturnResult(sqlmock.NewResult(0, 1))
	h.mock.ExpectCommit()

	var calls int
	if err := RunInTx(context.Background(), h.db, deleteOne(&calls)); err != nil {
		t.Errorf("RunInTx: %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_DoesNotRetryOtherErrors(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	dup := &pgconn.PgError{Code: "23505"}
	h.mock.ExpectBegin()
	h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnError(dup)
	h.mock.ExpectRollback()

	var calls int
	if err := RunInTx(context.Background(), h.db, deleteOne(&calls)); err != dup { //nolint:errorlint // must be returned unchanged
		t.Errorf("err = %v, want %v unchanged", err, dup)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_GivesUpAfterMaxAttempts(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	for range txMaxAttempts {
		h.mock.ExpectBegin()
		h.mock.ExpectExec("DELETE FROM t WHERE id = $1").WillReturnError(&pgconn.PgError{Code: "40001"})
		h.mock.ExpectRollback()
	}

	var calls int
	err := RunInTx(context.Background(), h.db, deleteOne(&calls))
	if pe, ok := errors.AsType[*pgconn.PgError](err); !ok || pe.Code != "40001" {
		t.Errorf("err = %v, want wrapped PgError 40001", err)
	}
	if calls != txMaxAttempts {
		t.Errorf("calls = %d, want %d", calls, txMaxAttempts)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_StopsWhenContextDone(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	h.mock.ExpectBegin()
	h.mock.ExpectRollback()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	err := RunInTx(ctx, h.db, func(context.Context, Tx) error {
		calls++
		cancel()
		return &pgconn.PgError{Code: "40001"}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if !isSerializationFailure(err) {
		t.Errorf("err = %v, want the serialization failure kept", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_RollsBackOnPanic(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	h.mock.ExpectBegin()
	h.mock.ExpectRollback()

	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recover = %v, want boom", r)
			}
		}()
		_ = RunInTx(context.Background(), h.db, func(context.Context, Tx) error { panic("boom") })
	}()
	if err := h.mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestRunInTx_BeginError(t *testing.T) {
	h := setupDialect(t, postgresDriver, "postgresql")
	want := errors.New("begin failed")
	h.mock.ExpectBegin().WillReturnError(want)

	err := RunInTx(context.Background(), h.db, func(context.Context, Tx) error {
		t.Error("fn called after Begin failed")
		return nil
	})
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want %v", err, want)
	}
}
