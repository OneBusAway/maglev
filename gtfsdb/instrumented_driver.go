package gtfsdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

// metricsRecorderGate keeps migration and initial connection setup out of
// application query metrics. createDB enables it after migrations and pool setup.
type metricsRecorderGate struct {
	recorder DBQueryMetricsRecorder
	enabled  atomic.Bool
}

func (g *metricsRecorderGate) Enable() {
	g.enabled.Store(true)
}

func (g *metricsRecorderGate) RecordDBQuery(queryName, op string, err error) {
	if g == nil || !g.enabled.Load() || g.recorder == nil {
		return
	}
	g.recorder.RecordDBQuery(queryName, op, err)
}

func (g *metricsRecorderGate) RecordDBQueryDuration(queryName, op string, duration time.Duration, err error) {
	if g == nil || !g.enabled.Load() {
		return
	}
	if recorder, ok := g.recorder.(DBQueryDurationRecorder); ok {
		recorder.RecordDBQueryDuration(queryName, op, duration, err)
	}
}

// dsnConnector adapts drivers that implement only driver.Driver to the
// Connector interface required by sql.OpenDB.
type dsnConnector struct {
	driver driver.Driver
	dsn    string
}

func (c *dsnConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.driver.Open(c.dsn)
}

func (c *dsnConnector) Driver() driver.Driver {
	return c.driver
}

// metricsConnector wraps each physical SQLite connection before database/sql
// can prepare statements or begin transactions on it.
type metricsConnector struct {
	base     driver.Connector
	recorder DBQueryMetricsRecorder
}

func (c *metricsConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return wrapInstrumentedConn(conn, c.recorder), nil
}

func (c *metricsConnector) Driver() driver.Driver {
	return c.base.Driver()
}

// openSQLiteDB keeps the normal sql.Open path when metrics are disabled. With
// metrics enabled, the connector wrapper observes executions at the driver
// boundary, including prepared statements and statements run inside *sql.Tx.
func openSQLiteDB(dsn string, recorder DBQueryMetricsRecorder) (*sql.DB, error) {
	if recorder == nil {
		return sql.Open(DriverName, dsn)
	}

	connector, err := newSQLiteConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(&metricsConnector{base: connector, recorder: recorder}), nil
}

// instrumentedConn deliberately does not embed driver.Conn: optional driver
// interfaces must be forwarded explicitly so database/sql retains the
// underlying driver's context, transaction, ping, and validation behavior.
type instrumentedConn struct {
	conn     driver.Conn
	recorder DBQueryMetricsRecorder
}

func (c *instrumentedConn) Unwrap() driver.Conn {
	return c.conn
}

func (c *instrumentedConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return c.wrapStmt(query, stmt), nil
}

func (c *instrumentedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := c.conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return c.wrapStmt(query, stmt), nil
}

func (c *instrumentedConn) wrapStmt(query string, stmt driver.Stmt) driver.Stmt {
	return &instrumentedStmt{
		Stmt:      stmt,
		queryName: extractQueryName(query),
		recorder:  c.recorder,
	}
}

func (c *instrumentedConn) Close() error {
	return c.conn.Close()
}

func (c *instrumentedConn) Begin() (driver.Tx, error) {
	return c.conn.Begin()
}

func (c *instrumentedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	if execer, ok := c.conn.(driver.ExecerContext); ok {
		result, err := execer.ExecContext(ctx, query, args)
		if err != driver.ErrSkip {
			recordDBOperation(c.recorder, extractQueryName(query), "exec", time.Since(start), err)
			return result, err
		}
	}
	return c.execPrepared(ctx, query, args, start)
}

func (c *instrumentedConn) execPrepared(ctx context.Context, query string, args []driver.NamedValue, started time.Time) (driver.Result, error) {
	stmt, err := c.prepareForExecution(ctx, query)
	if err != nil {
		recordDBOperation(c.recorder, extractQueryName(query), "exec", time.Since(started), err)
		return nil, err
	}
	defer stmt.Close()
	execer, ok := stmt.(driver.StmtExecContext)
	if !ok {
		return nil, fmt.Errorf("instrumented statement %q does not support context execution", query)
	}
	return execer.ExecContext(ctx, args)
}

func (c *instrumentedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	if queryer, ok := c.conn.(driver.QueryerContext); ok {
		rows, err := queryer.QueryContext(ctx, query, args)
		if err != driver.ErrSkip {
			if err != nil || rows == nil {
				recordDBOperation(c.recorder, extractQueryName(query), "query", time.Since(start), err)
				return rows, err
			}
			return newInstrumentedRows(ctx, rows, extractQueryName(query), "query", c.recorder, start), nil
		}
	}
	return c.queryPrepared(ctx, query, args, start)
}

func (c *instrumentedConn) queryPrepared(ctx context.Context, query string, args []driver.NamedValue, started time.Time) (driver.Rows, error) {
	stmt, err := c.prepareForExecution(ctx, query)
	if err != nil {
		recordDBOperation(c.recorder, extractQueryName(query), "query", time.Since(started), err)
		return nil, err
	}
	// database/sql owns the Rows returned below; it closes the statement only
	// after the returned rows have been closed when using this connection-local
	// fallback, so the statement must remain open until Rows.Close.
	queryer, ok := stmt.(*instrumentedStmt)
	if !ok {
		_ = stmt.Close()
		return nil, fmt.Errorf("prepared statement %q was not instrumented", query)
	}
	rows, err := queryer.queryUnrecorded(ctx, args)
	if err != nil || rows == nil {
		_ = stmt.Close()
		recordDBOperation(c.recorder, extractQueryName(query), "query", time.Since(started), err)
		return rows, err
	}
	return &statementRows{instrumentedRows: newInstrumentedRows(ctx, rows, extractQueryName(query), "query", c.recorder, started), stmt: stmt}, nil
}

func (c *instrumentedConn) prepareForExecution(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.PrepareContext(ctx, query)
	if err == driver.ErrSkip {
		return c.Prepare(query)
	}
	return stmt, err
}

func (c *instrumentedConn) CheckNamedValue(value *driver.NamedValue) error {
	checker, ok := c.conn.(driver.NamedValueChecker)
	if !ok {
		return driver.ErrSkip
	}
	return checker.CheckNamedValue(value)
}

func (c *instrumentedConn) wrapTxOptions(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	return beginner.BeginTx(ctx, opts)
}

func (c *instrumentedConn) ping(ctx context.Context) error {
	pinger, ok := c.conn.(driver.Pinger)
	if !ok {
		// database/sql treats a connection without Pinger as successfully pinged
		// once it has acquired the connection. Preserve that behavior.
		return nil
	}
	return pinger.Ping(ctx)
}

func (c *instrumentedConn) resetSession(ctx context.Context) error {
	resetter, ok := c.conn.(driver.SessionResetter)
	if !ok {
		return nil
	}
	return resetter.ResetSession(ctx)
}

func (c *instrumentedConn) isValid() bool {
	validator, ok := c.conn.(driver.Validator)
	if !ok {
		return true
	}
	return validator.IsValid()
}

// instrumentedConnWithCapabilities is used for modernc.org/sqlite, whose
// connection supports additional optional interfaces that must not be hidden.
type instrumentedConnWithCapabilities struct {
	*instrumentedConn
}

func (c *instrumentedConnWithCapabilities) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.wrapTxOptions(ctx, opts)
}

func (c *instrumentedConnWithCapabilities) Ping(ctx context.Context) error {
	return c.ping(ctx)
}

func (c *instrumentedConnWithCapabilities) ResetSession(ctx context.Context) error {
	return c.resetSession(ctx)
}

func (c *instrumentedConnWithCapabilities) IsValid() bool {
	return c.isValid()
}

// instrumentedStmt retains the SQL text from Prepare so sqlc's query name is
// available when the statement is later executed directly or through Tx.Stmt.
type instrumentedStmt struct {
	driver.Stmt
	queryName string
	recorder  DBQueryMetricsRecorder
}

func (s *instrumentedStmt) Exec(args []driver.Value) (driver.Result, error) {
	start := time.Now()
	result, err := s.Stmt.Exec(args)
	recordDBOperation(s.recorder, s.queryName, "exec", time.Since(start), err)
	return result, err
}

func (s *instrumentedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	if execer, ok := s.Stmt.(driver.StmtExecContext); ok {
		result, err := execer.ExecContext(ctx, args)
		if err != driver.ErrSkip {
			recordDBOperation(s.recorder, s.queryName, "exec", time.Since(start), err)
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		recordDBOperation(s.recorder, s.queryName, "exec", time.Since(start), err)
		return nil, err
	}
	values, err := namedValuesToValues(args)
	if err != nil {
		recordDBOperation(s.recorder, s.queryName, "exec", time.Since(start), err)
		return nil, err
	}
	// Exec performs the driver call and records its duration. The conversion
	// above mirrors database/sql's fallback for drivers without StmtExecContext.
	return s.Exec(values)
}

func (s *instrumentedStmt) Query(args []driver.Value) (driver.Rows, error) {
	start := time.Now()
	rows, err := s.Stmt.Query(args)
	if err != nil || rows == nil {
		recordDBOperation(s.recorder, s.queryName, "query", time.Since(start), err)
		return rows, err
	}
	return newInstrumentedRows(context.Background(), rows, s.queryName, "query", s.recorder, start), nil
}

func (s *instrumentedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, err := s.queryUnrecorded(ctx, args)
	if err != nil || rows == nil {
		recordDBOperation(s.recorder, s.queryName, "query", time.Since(start), err)
		return rows, err
	}
	return newInstrumentedRows(ctx, rows, s.queryName, "query", s.recorder, start), nil
}

func (s *instrumentedStmt) queryUnrecorded(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if queryer, ok := s.Stmt.(driver.StmtQueryContext); ok {
		rows, err := queryer.QueryContext(ctx, args)
		if err != driver.ErrSkip {
			return rows, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values, err := namedValuesToValues(args)
	if err != nil {
		return nil, err
	}
	return s.Stmt.Query(values)
}

func namedValuesToValues(args []driver.NamedValue) ([]driver.Value, error) {
	values := make([]driver.Value, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, fmt.Errorf("driver does not support named argument %q", arg.Name)
		}
		value, err := driver.DefaultParameterConverter.ConvertValue(arg.Value)
		if err != nil {
			return nil, fmt.Errorf("converting argument %d: %w", i+1, err)
		}
		values[i] = value
	}
	return values, nil
}

func recordDBOperation(recorder DBQueryMetricsRecorder, queryName, op string, duration time.Duration, err error) {
	if recorder == nil {
		return
	}
	recorder.RecordDBQuery(queryName, op, err)
	if durationRecorder, ok := recorder.(DBQueryDurationRecorder); ok {
		durationRecorder.RecordDBQueryDuration(queryName, op, duration, err)
	}
}

// instrumentedRows measures a query until its result rows are closed. This
// includes SQLite's lazy stepping and the time spent consuming rows, regardless
// of whether a driver executes the first step in Query or in Rows.Next.
type instrumentedRows struct {
	driver.Rows
	ctx       context.Context
	queryName string
	op        string
	recorder  DBQueryMetricsRecorder
	started   time.Time
	once      sync.Once
	exhausted atomic.Bool
}

type statementRows struct {
	*instrumentedRows
	stmt driver.Stmt
}

func (r *statementRows) Close() error {
	rowsErr := r.instrumentedRows.Close()
	stmtErr := r.stmt.Close()
	if rowsErr != nil {
		return rowsErr
	}
	return stmtErr
}

func newInstrumentedRows(ctx context.Context, rows driver.Rows, queryName, op string, recorder DBQueryMetricsRecorder, started time.Time) *instrumentedRows {
	return &instrumentedRows{
		Rows:      rows,
		ctx:       ctx,
		queryName: queryName,
		op:        op,
		recorder:  recorder,
		started:   started,
	}
}

func (r *instrumentedRows) finish(err error) {
	r.once.Do(func() {
		recordDBOperation(r.recorder, r.queryName, r.op, time.Since(r.started), err)
	})
}

func (r *instrumentedRows) Close() error {
	err := r.Rows.Close()
	recordedErr := err
	if recordedErr == nil && !r.exhausted.Load() && r.ctx != nil {
		recordedErr = r.ctx.Err()
	}
	r.finish(recordedErr)
	return err
}

func (r *instrumentedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == io.EOF {
		r.exhausted.Store(true)
	} else if err != nil {
		r.finish(err)
	}
	return err
}

func (r *instrumentedRows) HasNextResultSet() bool {
	rows, ok := r.Rows.(driver.RowsNextResultSet)
	return ok && rows.HasNextResultSet()
}

func (r *instrumentedRows) NextResultSet() error {
	rows, ok := r.Rows.(driver.RowsNextResultSet)
	if !ok {
		return io.EOF
	}
	err := rows.NextResultSet()
	if err == nil {
		r.exhausted.Store(false)
	}
	if err != nil && err != io.EOF {
		r.finish(err)
	}
	return err
}

func (r *instrumentedRows) ColumnTypeDatabaseTypeName(index int) string {
	if rows, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return rows.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *instrumentedRows) ColumnTypeLength(index int) (int64, bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypeLength); ok {
		return rows.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *instrumentedRows) ColumnTypeNullable(index int) (bool, bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypeNullable); ok {
		return rows.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *instrumentedRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypePrecisionScale); ok {
		return rows.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

func (r *instrumentedRows) ColumnTypeScanType(index int) reflect.Type {
	if rows, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return rows.ColumnTypeScanType(index)
	}
	return reflect.TypeOf(new(any)).Elem()
}

var (
	_ driver.Connector                      = (*metricsConnector)(nil)
	_ driver.Conn                           = (*instrumentedConn)(nil)
	_ driver.ConnPrepareContext             = (*instrumentedConn)(nil)
	_ driver.ExecerContext                  = (*instrumentedConn)(nil)
	_ driver.QueryerContext                 = (*instrumentedConn)(nil)
	_ driver.NamedValueChecker              = (*instrumentedConn)(nil)
	_ driver.ConnBeginTx                    = (*instrumentedConnWithCapabilities)(nil)
	_ driver.Pinger                         = (*instrumentedConnWithCapabilities)(nil)
	_ driver.SessionResetter                = (*instrumentedConnWithCapabilities)(nil)
	_ driver.Validator                      = (*instrumentedConnWithCapabilities)(nil)
	_ driver.Stmt                           = (*instrumentedStmt)(nil)
	_ driver.StmtExecContext                = (*instrumentedStmt)(nil)
	_ driver.StmtQueryContext               = (*instrumentedStmt)(nil)
	_ driver.Rows                           = (*instrumentedRows)(nil)
	_ driver.RowsNextResultSet              = (*instrumentedRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*instrumentedRows)(nil)
	_ driver.RowsColumnTypeLength           = (*instrumentedRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*instrumentedRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*instrumentedRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*instrumentedRows)(nil)
)
