package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"go.opentelemetry.io/otel/codes"
	otelsemconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/semconv/v1.43.0/dbconv"
	"go.opentelemetry.io/otel/trace"

	"github.com/fikrimohammad/go-servicekit/observability/metrics"
	"github.com/fikrimohammad/go-servicekit/observability/tracer"
)

// tracerScope is the OTel instrumentation scope name.
const tracerScope = "db.query"

var (
	// metricDuration is the OTel metric name emitted per executed statement.
	metricDuration = dbconv.ClientOperationDuration{}.Name()

	// metricDurationInstrument takes its name, unit, and description from
	// semconv, so it is identical to redis's and both register in one metrics
	// client without conflict.
	metricDurationInstrument = metrics.Instrument{
		Name:        metricDuration,
		Unit:        dbconv.ClientOperationDuration{}.Unit(),
		Description: dbconv.ClientOperationDuration{}.Description(),
	}
)

// sqlOpRE matches the leading SQL verb used for the db.operation.name
// attribute, after any leading whitespace, block or line comments (as
// sqlcommenter adds), and opening parentheses.
var sqlOpRE = regexp.MustCompile(`(?is)^(?:\s+|/\*.*?\*/|--[^\n]*\n|\()*(SELECT|INSERT|UPDATE|DELETE|WITH|REPLACE|MERGE|CALL|CREATE|ALTER|DROP|TRUNCATE|SET|EXPLAIN|SHOW|DESCRIBE|VACUUM|ANALYZE)\b`)

// Queryer executes read queries (SELECT).
type Queryer interface {
	// NamedSelectContext binds the named placeholders in query with arg, then
	// runs a SELECT storing the result rows into dest (a *[]T).
	NamedSelectContext(ctx context.Context, dest any, query string, arg any) error
	// NamedGetContext binds the named placeholders in query with arg, then runs
	// a query expecting a single result row and stores it into dest. It returns
	// [sql.ErrNoRows] when the query returns no rows.
	NamedGetContext(ctx context.Context, dest any, query string, arg any) error
}

// Execer executes write queries (INSERT/UPDATE/DELETE).
type Execer interface {
	// NamedExecContext binds the named placeholders in query with arg, then
	// runs an INSERT/UPDATE/DELETE and returns the result.
	NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error)
}

// DB is the connection contract: it queries, executes, opens transactions, and
// manages the underlying connection pool. It embeds [Queryer] and [Execer].
// A DB is safe for concurrent use by multiple goroutines.
type DB interface {
	// Begin opens a transaction. Call Tx.Commit or Tx.Rollback to finish it.
	Begin(ctx context.Context) (Tx, error)
	// Close releases the underlying database connection pool.
	Close() error
	Queryer
	Execer
}

// Tx is the transaction contract: it queries and executes inside the
// transaction, and manages its lifecycle. It embeds [Queryer] and [Execer].
type Tx interface {
	// Commit commits the transaction.
	Commit() error
	// Rollback aborts the transaction.
	Rollback() error
	Queryer
	Execer
}

// meta carries the attributes held by every instrumented execution target.
type meta struct {
	systemName string // db.system.name, from the driver
	namespace  string // db.namespace, the database name ("" when unknown)
	serverAddr string // server.address ("" when unknown)
	serverPort int    // server.port (0 when unknown)

	// metrics and tracer override the OTel global providers when non-nil.
	metrics metrics.Client
	tracer  tracer.Client
}

// Option configures a DB returned by [Connect].
type Option func(*options)

type options struct {
	metrics metrics.Client
	tracer  tracer.Client
}

// WithMetrics injects a metrics client for the instrumented executions. A nil
// client falls back to the OTel global meter provider (otel.SetMeterProvider).
func WithMetrics(m metrics.Client) Option {
	return func(o *options) { o.metrics = m }
}

// WithTracer injects a tracer client for the instrumented executions. A nil
// client falls back to the OTel global tracer provider (otel.SetTracerProvider).
func WithTracer(t tracer.Client) Option {
	return func(o *options) { o.tracer = t }
}

// Connect applies [Config.SetDefaults] and [Config.Validate], opens a database
// from the resulting config (using Config.DSN when set, otherwise building a
// driver-specific data source name), applies the pool settings, pings it, and
// returns an instrumented [DB]. The ctx bounds the initial ping; if it is done
// first, Connect returns an error wrapping its cause. It returns an error if
// validation fails or the database cannot be opened or pinged. Metrics and
// tracing use the OTel global providers unless overridden with [WithMetrics] or
// [WithTracer].
func Connect(ctx context.Context, cfg Config, opts ...Option) (DB, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	cfg = cfg.SetDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	spec, ok := driverFor(cfg.Driver)
	if !ok {
		spec = genericDriver(cfg.Driver)
	}

	dsn := spec.dsn(cfg)
	if dsn == "" {
		return nil, fmt.Errorf("db: driver %q requires Config.DSN", cfg.Driver)
	}

	raw, err := sqlx.ConnectContext(ctx, spec.name, dsn)
	if err != nil {
		return nil, fmt.Errorf("db: connect %s: %w", spec.systemName, err)
	}
	applyPool(raw, cfg)

	info := spec.connInfo(cfg)

	return &dbConn{
		DB:     raw,
		driver: spec,
		meta: meta{
			systemName: spec.systemName,
			namespace:  info.database,
			serverAddr: info.host,
			serverPort: info.port,
			metrics:    o.metrics,
			tracer:     o.tracer,
		},
	}, nil
}

// applyPool applies the non-zero pool settings from cfg to raw.
func applyPool(raw *sqlx.DB, cfg Config) {
	if cfg.MaxOpenConns > 0 {
		raw.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		raw.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		raw.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime > 0 {
		raw.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	}
}

var (
	_ DB = (*dbConn)(nil)
	_ Tx = (*dbTx)(nil)
)

// dbConn implements DB against a *sqlx.DB.
type dbConn struct {
	*sqlx.DB
	meta

	driver driverSpec
}

// NamedSelectContext binds the named placeholders in query with arg, then runs
// a SELECT storing the result rows into dest (a *[]T, per sqlx semantics).
func (d *dbConn) NamedSelectContext(ctx context.Context, dest any, query string, arg any) error {
	return execute(ctx, d.driver, d.meta, "select", query, arg, func(ctx context.Context, q string, args []any) error {
		return d.SelectContext(ctx, dest, q, args...)
	})
}

// NamedGetContext binds the named placeholders in query with arg, then runs a
// query expecting a single result row and stores it into dest. It returns
// [sql.ErrNoRows] when the query returns no rows.
func (d *dbConn) NamedGetContext(ctx context.Context, dest any, query string, arg any) error {
	return execute(ctx, d.driver, d.meta, "get", query, arg, func(ctx context.Context, q string, args []any) error {
		return d.GetContext(ctx, dest, q, args...)
	})
}

// NamedExecContext binds the named placeholders in query with arg, then runs
// an INSERT/UPDATE/DELETE and returns the result.
func (d *dbConn) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) {
	var res sql.Result
	err := execute(ctx, d.driver, d.meta, "exec", query, arg, func(ctx context.Context, q string, args []any) error {
		var e error
		res, e = d.ExecContext(ctx, q, args...)
		return e
	})
	return res, err
}

// Begin opens a transaction. Call Tx.Commit or Tx.Rollback to finish it.
func (d *dbConn) Begin(ctx context.Context) (Tx, error) {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &dbTx{tx: tx, driver: d.driver, meta: d.meta}, nil
}

// Close releases the underlying database connection pool.
func (d *dbConn) Close() error { return d.DB.Close() }

// dbTx implements Tx against a *sqlx.Tx.
type dbTx struct {
	meta

	tx     *sqlx.Tx
	driver driverSpec
}

// NamedSelectContext runs a SELECT inside the transaction, storing the result
// rows into dest (a *[]T, per sqlx semantics).
func (t *dbTx) NamedSelectContext(ctx context.Context, dest any, query string, arg any) error {
	return execute(ctx, t.driver, t.meta, "select", query, arg, func(ctx context.Context, q string, args []any) error {
		return t.tx.SelectContext(ctx, dest, q, args...)
	})
}

// NamedGetContext runs a query expecting a single result row inside the
// transaction and stores it into dest. It returns [sql.ErrNoRows] when the query
// returns no rows.
func (t *dbTx) NamedGetContext(ctx context.Context, dest any, query string, arg any) error {
	return execute(ctx, t.driver, t.meta, "get", query, arg, func(ctx context.Context, q string, args []any) error {
		return t.tx.GetContext(ctx, dest, q, args...)
	})
}

// NamedExecContext runs an INSERT/UPDATE/DELETE inside the transaction and
// returns the result.
func (t *dbTx) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) {
	var res sql.Result
	err := execute(ctx, t.driver, t.meta, "exec", query, arg, func(ctx context.Context, q string, args []any) error {
		var e error
		res, e = t.tx.ExecContext(ctx, q, args...)
		return e
	})
	return res, err
}

// Commit commits the transaction.
func (t *dbTx) Commit() error { return t.tx.Commit() }

// Rollback aborts the transaction.
func (t *dbTx) Rollback() error { return t.tx.Rollback() }

// execute binds the named query, then runs fn against the bound query. Binding
// is pure logic: a failure here returns directly and is never instrumented.
func execute(ctx context.Context, d driverSpec, m meta, op, query string, arg any, fn func(context.Context, string, []any) error) error {
	bound, args, err := bindQuery(d, query, arg)
	if err != nil {
		return err
	}
	return m.instrument(ctx, op, bound, func(ctx context.Context) error {
		return fn(ctx, bound, args)
	})
}

// metricsClient returns the injected metrics client, or metrics.Default() when
// none was injected. It is resolved per call so a later otel.SetMeterProvider
// still applies.
func (m meta) metricsClient() metrics.Client {
	if m.metrics != nil {
		return m.metrics
	}
	return metrics.Default()
}

// tracerClient returns the injected tracer client, or tracer.Default() when
// none was injected. It is resolved per call so a later otel.SetTracerProvider
// still applies.
func (m meta) tracerClient() tracer.Client {
	if m.tracer != nil {
		return m.tracer
	}
	return tracer.Default()
}

// instrument records one span and one duration histogram sample around fn,
// which is the actual statement execution.
func (m meta) instrument(ctx context.Context, op, query string, fn func(context.Context) error) error {
	opName := operationName(op, query)

	// The base attributes are set at start so samplers can read them.
	ctx, span := m.tracerClient().Tracer(tracerScope).Start(ctx, opName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(tracer.Attrs(m.attrs(opName, "", ""))...),
	)
	start := time.Now()
	err := fn(ctx)

	// sql.ErrNoRows is a normal "not found" result, not a failure; the caller
	// still receives it.
	var code, errType string
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		span.SetStatus(codes.Error, err.Error())
		code, errType = errorInfo(err)
	}

	attrs := m.attrs(opName, code, errType)
	spanAttrs := maps.Clone(attrs)
	spanAttrs[string(otelsemconv.DBQueryTextKey)] = query
	span.SetAttributes(tracer.Attrs(spanAttrs)...)
	span.End()

	_ = m.metricsClient().Record(ctx, metricDurationInstrument, time.Since(start).Seconds(), attrs)
	return err
}

// attrs builds the metric attributes for one statement. Empty values are
// omitted, so error.type and db.response.status_code appear only on failure,
// and db.response.status_code only when the driver reports a code.
func (m meta) attrs(opName, code, errType string) map[string]any {
	a := map[string]any{
		string(otelsemconv.DBOperationNameKey): opName,
	}
	if m.systemName != "" {
		a[string(otelsemconv.DBSystemNameKey)] = m.systemName
	}
	if m.namespace != "" {
		a[string(otelsemconv.DBNamespaceKey)] = m.namespace
	}
	if m.serverAddr != "" {
		a[string(otelsemconv.ServerAddressKey)] = m.serverAddr
	}
	if m.serverPort > 0 {
		a[string(otelsemconv.ServerPortKey)] = m.serverPort
	}
	if code != "" {
		a[string(otelsemconv.DBResponseStatusCodeKey)] = code
	}
	if errType != "" {
		a[string(otelsemconv.ErrorTypeKey)] = errType
	}
	return a
}

// operationName returns the leading SQL verb of the query (e.g. "SELECT"),
// falling back to the caller-supplied operation op when the query does not
// start with a recognizable keyword (e.g. a bare named query).
func operationName(op, query string) string {
	if m := sqlOpRE.FindStringSubmatch(query); len(m) > 1 {
		return strings.ToUpper(m[1])
	}
	return strings.ToUpper(op)
}

// RunInTx runs fn inside a transaction opened with [DB.Begin] and commits it
// when fn returns nil. If fn returns an error or panics, the transaction is
// rolled back and the error (or panic) is propagated. When Begin, fn, or Commit
// fails with a serialization failure (PostgreSQL SQLSTATE 40001, or MySQL error
// 1213, whose SQLSTATE is 40001), the whole transaction is retried in a fresh
// transaction, up to attempts runs in total; attempts below 1 mean 1. fn may
// therefore run more than once and must not have side effects outside tx.
//
// The last error is returned unwrapped, so callers can inspect the driver
// error. A done ctx stops further retries, because Begin then fails with the
// context error. Serialization failures occur only under REPEATABLE READ or
// SERIALIZABLE isolation; set it on the server or as fn's first statement.
func RunInTx(ctx context.Context, d DB, attempts int, fn func(ctx context.Context, tx Tx) error) error {
	var err error
	// ponytail: immediate retry with no backoff; add jittered backoff if
	// hot-row contention keeps exhausting attempts.
	for range max(attempts, 1) {
		if err = runTx(ctx, d, fn); !isSerializationFailure(err) {
			return err
		}
	}
	return err
}

// runTx runs fn in one transaction, committing on success. The deferred
// Rollback undoes the work on error or panic, and is a no-op after Commit.
func runTx(ctx context.Context, d DB, fn func(ctx context.Context, tx Tx) error) error {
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
