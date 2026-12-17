package gtfsdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
)

// roundTo7 rounds a float64 to 7 decimal places (~1.1cm precision, plenty
// for region-level bounding boxes).
func roundTo7(v float64) float64 {
	return math.Round(v*1e7) / 1e7
}

// buildAgencyRegionBounds repopulates agency_region_bounds from the stops each agency's
// routes serve. The table is rebuilt rather than updated in place because an import
// replaces the whole feed, and an agency can lose all its stops between feed versions.
// It runs in the import transaction, so a failure here rolls back the whole import and
// never leaves new stops with old bounds.
func buildAgencyRegionBounds(ctx context.Context, qtx *Queries) error {
	if err := qtx.ClearAgencyRegionBounds(ctx); err != nil {
		return fmt.Errorf("failed to clear agency region bounds: %w", err)
	}
	rows, err := qtx.GetStopBoundsPerAgency(ctx)
	if err != nil {
		return fmt.Errorf("failed to compute agency region bounds: %w", err)
	}
	for _, row := range rows {
		err := qtx.CreateAgencyRegionBounds(ctx, CreateAgencyRegionBoundsParams{
			AgencyID: row.AgencyID,
			Lat:      roundTo7((row.MinLat + row.MaxLat) / 2),
			Lon:      roundTo7((row.MinLon + row.MaxLon) / 2),
			LatSpan:  roundTo7(row.MaxLat - row.MinLat),
			LonSpan:  roundTo7(row.MaxLon - row.MinLon),
		})
		if err != nil {
			return fmt.Errorf("failed to store region bounds for agency %s: %w", row.AgencyID, err)
		}
	}
	return nil
}

// backfillAgencyRegionBounds builds agency_region_bounds for a database imported before
// the table existed. An import is skipped when the feed hash is unchanged, so such a
// database would otherwise serve no coverage for as long as its feed stays the same. It
// rebuilds only when some stop is served by a route, so a feed with no served stops
// doesn't rebuild on every start.
func (c *Client) backfillAgencyRegionBounds(ctx context.Context) error {
	var stored, served int
	err := c.DB.QueryRowContext(ctx, `
		SELECT
			(SELECT EXISTS (SELECT 1 FROM agency_region_bounds)),
			(SELECT EXISTS (SELECT 1 FROM stop_routes))
	`).Scan(&stored, &served)
	if err != nil {
		return fmt.Errorf("failed to check agency region bounds: %w", err)
	}
	if stored > 0 || served == 0 {
		return nil
	}

	slog.Default().Info("rebuilding agency region bounds")
	return c.withTransaction(ctx, nil, "backfill_agency_region_bounds", func(tx *sql.Tx) error {
		return buildAgencyRegionBounds(ctx, c.Queries.WithTx(tx))
	})
}
