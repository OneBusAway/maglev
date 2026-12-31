package gtfs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
)

func newTestGtfsDB(t *testing.T) *gtfsdb.Client {
	t.Helper()
	client, err := gtfsdb.NewClient(gtfsdb.Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// newBoundsManager returns a manager whose database stores bounds, as an import
// would have stored them.
func newBoundsManager(t *testing.T, bounds map[string]RegionBounds) *Manager {
	t.Helper()
	client := newTestGtfsDB(t)
	for agencyID, b := range bounds {
		err := client.Queries.CreateAgencyRegionBounds(context.Background(), gtfsdb.CreateAgencyRegionBoundsParams{
			AgencyID: agencyID, Lat: b.Lat, Lon: b.Lon, LatSpan: b.LatSpan, LonSpan: b.LonSpan,
		})
		require.NoError(t, err)
	}
	return &Manager{GtfsDB: client}
}

func TestGetRegionBounds(t *testing.T) {
	t.Run("No stored bounds gives nil without an error", func(t *testing.T) {
		bounds, err := newBoundsManager(t, nil).GetRegionBounds(context.Background())
		require.NoError(t, err)
		assert.Nil(t, bounds)
	})

	t.Run("Stored bounds are returned per agency", func(t *testing.T) {
		stored := map[string]RegionBounds{
			"agency1": {Lat: 1.0, Lon: 2.0, LatSpan: 3.0, LonSpan: 4.0},
			"agency2": {Lat: 5.0, Lon: 6.0, LatSpan: 7.0, LonSpan: 8.0},
		}
		bounds, err := newBoundsManager(t, stored).GetRegionBounds(context.Background())
		require.NoError(t, err)
		assert.Equal(t, stored, bounds)
	})

	t.Run("A failed read is an error, not empty bounds", func(t *testing.T) {
		manager := newBoundsManager(t, map[string]RegionBounds{"agency1": {Lat: 1.0}})
		_, err := manager.GtfsDB.DB.Exec(`DROP TABLE agency_region_bounds`)
		require.NoError(t, err)

		bounds, err := manager.GetRegionBounds(context.Background())
		require.Error(t, err)
		assert.Nil(t, bounds)
	})

	t.Run("A canceled context is an error", func(t *testing.T) {
		manager := newBoundsManager(t, map[string]RegionBounds{"agency1": {Lat: 1.0}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		bounds, err := manager.GetRegionBounds(ctx)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, bounds)
	})
}
