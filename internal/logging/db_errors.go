package logging

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
)

// WarnIfRealDBError logs a warning when err is a non-nil, non-ErrNoRows DB
// error. ErrNoRows is the legitimate "row missing" case and is silent on
// purpose; everything else (timeout, connection failure, corrupt row, ...) is
// infrastructure noise an operator should see.
//
// Callers that have a graceful fallback for both cases should call this
// helper next to their fallback `return`, keeping each call site to one
// line and the function body's cognitive complexity flat.
func WarnIfRealDBError(err error, op string, attrs ...any) {
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return
	}
	slog.Warn(op, append(attrs, slog.String("error", err.Error()))...)
}

// LogQueryError logs database query errors, skipping client side cancellations
// on purpose to avoid noisy logs.
func LogQueryError(logger *slog.Logger, msg string, err error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		logger.Warn(msg, "error", err)
	case !errors.Is(err, context.Canceled):
		logger.Error(msg, "error", err)
	}
}
