package gtfsdb

import (
	"context"
	"fmt"
	"math"
)

// roundTo7 rounds a float64 to 7 decimal places (~1.1cm precision, plenty
// for region-level bounding boxes).
func roundTo7(v float64) float64 {
	return math.Round(v*1e7) / 1e7
}

// buildAgencyRegionBounds repopulates agency_region_bounds from the stops each agency's
// routes serve, read from stop_agencies, which must already be built. The table is rebuilt rather than updated in place because an import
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
