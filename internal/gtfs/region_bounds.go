package gtfs

import (
	"context"
)

// GetRegionBounds returns each agency's coverage area as stored by the last import. It
// reads the database rather than a value cached by this process, so it matches the feed
// the database serves even when another process imported it. An empty table gives
// (nil, nil); a failed read gives an error, so the caller can tell the two apart.
func (manager *Manager) GetRegionBounds(ctx context.Context) (map[string]RegionBounds, error) {
	rows, err := manager.GtfsDB.Queries.ListAgencyRegionBounds(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	result := make(map[string]RegionBounds, len(rows))
	for _, row := range rows {
		result[row.AgencyID] = RegionBounds{
			Lat:     row.Lat,
			Lon:     row.Lon,
			LatSpan: row.LatSpan,
			LonSpan: row.LonSpan,
		}
	}
	return result, nil
}
