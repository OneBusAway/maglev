package gtfsdb

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"log/slog"
	"strings"

	"maglev.onebusaway.org/internal/logging"
)

// batchInsert describes a multi-row INSERT that insertInBatches runs.
type batchInsert[T any] struct {
	table      string
	columns    []string
	appendArgs func(args []any, row T) []any // appends one row's values in column order
	// progressInterval is how many rows go in between progress log lines.
	progressInterval int
	// insertPrefix overrides "INSERT INTO" when a table uses OR IGNORE or OR REPLACE (e.g. "INSERT OR IGNORE INTO").
	insertPrefix string
}

// bulkInsertLogger returns the logger that the batch inserts log through. It
// reads slog.Default on each call, so it follows a default logger that changes
// after the package loads.
func bulkInsertLogger() *slog.Logger {
	return slog.Default().With(slog.String("component", "bulk_insert"))
}

// bulkInsertRows runs insertInBatches in tx, or in a transaction of its own
// when tx is nil, and logs the start and the number of rows inserted.
func bulkInsertRows[T any](ctx context.Context, c *Client, tx *sql.Tx, insert batchInsert[T], rows iter.Seq[T]) error {
	logger := bulkInsertLogger()
	logging.LogOperation(logger, "inserting_"+insert.table)

	batchSize := c.config.SafeBatchSize(len(insert.columns))
	var inserted int
	if err := c.withTransaction(ctx, tx, "bulk_insert_"+insert.table, func(tx *sql.Tx) error {
		var err error
		inserted, err = insertInBatches(ctx, tx, batchSize, insert, rows)
		return err
	}); err != nil {
		return err
	}

	logging.LogOperation(logger, insert.table+"_inserted", slog.Int("count", inserted))
	return nil
}

// insertInBatches inserts rows in multi-row INSERT statements of up to
// batchSize rows, in the order the rows arrive. It holds one batch at a time,
// so its memory doesn't grow with the number of rows. Full batches share one
// prepared statement. It returns the number of rows inserted.
func insertInBatches[T any](ctx context.Context, tx *sql.Tx, batchSize int, insert batchInsert[T], rows iter.Seq[T]) (int, error) {
	w, err := newBatchWriter(tx, batchSize, insert)
	if err != nil {
		return 0, err
	}
	defer w.close()

	for row := range rows {
		if err := w.add(ctx, row); err != nil {
			return w.inserted, err
		}
	}
	return w.finish(ctx)
}

// batchWriter inserts the rows passed to add in multi-row INSERT statements of
// up to batchSize rows, in the order they arrive. Unlike insertInBatches, it
// lets a caller that produces rows for several tables in one pass write each
// table in batches. Call finish to insert the last partial batch, and close to
// release the prepared statement.
type batchWriter[T any] struct {
	tx          *sql.Tx
	insert      batchInsert[T]
	batchSize   int
	fullBatch   *sql.Stmt
	args        []any
	rowsInBatch int
	inserted    int
}

func newBatchWriter[T any](tx *sql.Tx, batchSize int, insert batchInsert[T]) (*batchWriter[T], error) {
	if batchSize < 1 {
		return nil, fmt.Errorf("batch size for %s must be at least 1, got %d", insert.table, batchSize)
	}
	return &batchWriter[T]{
		tx:        tx,
		insert:    insert,
		batchSize: batchSize,
		args:      make([]any, 0, batchSize*len(insert.columns)),
	}, nil
}

// add queues row and inserts the batch once it is full.
func (w *batchWriter[T]) add(ctx context.Context, row T) error {
	w.args = w.insert.appendArgs(w.args, row)
	w.rowsInBatch++
	if w.rowsInBatch == w.batchSize {
		return w.flush(ctx)
	}
	return nil
}

// finish inserts the last partial batch, logs the final count and returns the
// number of rows inserted.
func (w *batchWriter[T]) finish(ctx context.Context) (int, error) {
	if err := w.flush(ctx); err != nil {
		return w.inserted, err
	}
	// The last line shows the final count, unless the flush above already
	// logged it on an interval boundary.
	if w.inserted%w.insert.progressInterval != 0 {
		w.logProgress(w.inserted)
	}
	return w.inserted, nil
}

// close releases the prepared statement for full batches. It does not insert
// queued rows; call finish for that.
func (w *batchWriter[T]) close() {
	if w.fullBatch != nil {
		_ = w.fullBatch.Close()
		w.fullBatch = nil
	}
}

func (w *batchWriter[T]) flush(ctx context.Context) error {
	if w.rowsInBatch == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// insert.query writes only the fixed table and column names and "?"
	// placeholders; every value is bound. Sonar's dynamic-SQL rule (S2077)
	// can't see that, hence the NOSONAR markers on the two calls below.
	var err error
	if w.rowsInBatch == w.batchSize {
		if w.fullBatch == nil {
			if w.fullBatch, err = w.tx.PrepareContext(ctx, w.insert.query(w.batchSize)); err != nil { // NOSONAR
				return fmt.Errorf("failed to prepare %s batch: %w", w.insert.table, err)
			}
		}
		_, err = w.fullBatch.ExecContext(ctx, w.args...)
	} else {
		_, err = w.tx.ExecContext(ctx, w.insert.query(w.rowsInBatch), w.args...) // NOSONAR
	}
	if err != nil {
		return fmt.Errorf("failed to insert %s batch (rows %d-%d): %w", w.insert.table, w.inserted+1, w.inserted+w.rowsInBatch, err)
	}
	interval := w.insert.progressInterval
	if (w.inserted+w.rowsInBatch)/interval > w.inserted/interval {
		w.logProgress(w.inserted + w.rowsInBatch)
	}
	w.inserted += w.rowsInBatch
	w.args, w.rowsInBatch = w.args[:0], 0
	return nil
}

func (w *batchWriter[T]) logProgress(inserted int) {
	logging.LogOperation(bulkInsertLogger(), w.insert.table+"_progress", slog.Int("inserted", inserted))
}

// query returns the INSERT statement for the given number of rows.
// SECURITY: values are bound as placeholders; only fixed column names are
// written into the statement.
func (insert batchInsert[T]) query(rows int) string {
	row := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(insert.columns)), ", ") + ")"
	prefix := insert.insertPrefix
	if prefix == "" {
		prefix = "INSERT INTO"
	}
	var query strings.Builder
	query.WriteString(prefix + " " + insert.table + " (" + strings.Join(insert.columns, ", ") + ") VALUES ")
	for i := range rows {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString(row)
	}
	return query.String()
}
