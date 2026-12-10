package gtfs

import (
	"context"
	"math"

	"maglev.onebusaway.org/gtfsdb"
)

// roundTo7 rounds a float64 to 7 decimal places (~1.1cm precision, plenty
// for region-level bounding boxes).
func roundTo7(v float64) float64 {
	return math.Round(v*1e7) / 1e7
}

// computeRegionBounds calculates the geographic boundaries per agency. An empty
// result gives (nil, nil); a failed query gives an error, so the caller can tell
// the two apart.
func computeRegionBounds(ctx context.Context, gtfsDB *gtfsdb.Client) (map[string]*RegionBounds, error) {
	rows, err := gtfsDB.Queries.GetStopBoundsPerAgency(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	result := make(map[string]*RegionBounds, len(rows))
	for _, row := range rows {
		result[row.AgencyID] = &RegionBounds{
			Lat:     roundTo7((row.MinLat + row.MaxLat) / 2),
			Lon:     roundTo7((row.MinLon + row.MaxLon) / 2),
			LatSpan: roundTo7(row.MaxLat - row.MinLat),
			LonSpan: roundTo7(row.MaxLon - row.MinLon),
		}
	}

	return result, nil
}

func (manager *Manager) GetRegionBounds() map[string]RegionBounds {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	if manager.regionBounds == nil {
		return nil
	}
	result := make(map[string]RegionBounds, len(manager.regionBounds))
	for k, v := range manager.regionBounds {
		result[k] = *v
	}
	return result
}
