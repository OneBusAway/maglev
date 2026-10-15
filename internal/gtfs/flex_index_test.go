package gtfs

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/geo"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

func newFlexTestManager(t *testing.T, fixture string) *Manager {
	t.Helper()
	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      models.GetFixturePath(t, fixture),
		GTFSDataPath: ":memory:",
		Env:          appconf.Test,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	return manager
}

func TestFlexIndex_Alexandria(t *testing.T) {
	idx := newFlexTestManager(t, "alexandria-flex.zip").FlexIndex()

	assert.False(t, idx.IsFlexEmpty())
	assert.Equal(t, []string{"5088_77652"}, idx.OnDemandServiceIDsForRoute("77652"))
	assert.Equal(t, map[string]string{"5088_77652": "77652"}, idx.BareServiceIDs)
	assert.Nil(t, idx.OnDemandServiceIDsForStop("4258639"), "the stop is referenced by no rule")

	area := idx.FlexArea("area_1449")
	require.NotNil(t, area)
	assert.Equal(t, utils.CoordinateBounds{MinLat: 38.617508, MaxLat: 39.057831, MinLon: -77.5372039, MaxLon: -76.9092198}, area.Bounds)
	assert.Len(t, area.Polygons[0][0], 4239, "containment runs on the full geometry")
	assert.Nil(t, idx.FlexArea("nope"))

	assert.Equal(t, area.Bounds, idx.ServiceBounds["5088_77652"], "no rule-referenced stops, so the bounds are the zone bbox")
	assert.Equal(t, []string{"area_1449"}, idx.ServiceAreaIDs["5088_77652"])
	assert.Empty(t, idx.ServiceStops["5088_77652"])

	assert.Equal(t, []string{"5088_77652"}, idx.ServiceBoundsOverlapping(utils.CalculateBounds(38.836368, -77.049221, 600)))
	assert.Empty(t, idx.ServiceBoundsOverlapping(utils.CalculateBounds(47.6, -122.3, 600)))
}

func TestFlexIndex_CharlevoixStopPointers(t *testing.T) {
	idx := newFlexTestManager(t, "charlevoix-flex.zip").FlexIndex()

	assert.Equal(t, []string{"CC_CC3"}, idx.OnDemandServiceIDsForStop("CC_Ironton_Ferry_West"))
	assert.Equal(t, []string{"CC_CC3"}, idx.OnDemandServiceIDsForStop("CC_Ironton_Ferry_East"))
	assert.Equal(t, []string{"CC_CC1"}, idx.OnDemandServiceIDsForRoute("CC1"))
	assert.Equal(t, []string{"CC_CC2_med"}, idx.OnDemandServiceIDsForRoute("CC2_med"))

	assert.Empty(t, idx.ServiceAreaIDs["CC_CC3"], "a stop-group service has no zones")
	require.Len(t, idx.ServiceStops["CC_CC3"], 2)
	assert.Equal(t, "CC_Ironton_Ferry_East", idx.ServiceStops["CC_CC3"][0].StopID)
	assert.InDelta(t, 45.2558717411615, idx.ServiceStops["CC_CC3"][0].Lat, 1e-9)

	bounds := idx.ServiceBounds["CC_CC3"]
	assert.InDelta(t, 45.2558717411615, bounds.MinLat, 1e-9)
	assert.InDelta(t, 45.2562297144487, bounds.MaxLat, 1e-9)
	assert.InDelta(t, -85.1852474613293, bounds.MinLon, 1e-9)
	assert.InDelta(t, -85.181870904532, bounds.MaxLon, 1e-9)

	assert.ElementsMatch(t, []string{"charlevoix_county", "gaylord", "petoskey"}, idx.ServiceAreaIDs["CC_CC2_med"])
	assert.Len(t, idx.Areas, 4)
}

func TestFlexIndex_NonFlexFeedIsEmpty(t *testing.T) {
	idx := newFlexTestManager(t, "raba.zip").FlexIndex()
	assert.True(t, idx.IsFlexEmpty())
	assert.Nil(t, idx.OnDemandServiceIDsForRoute("1"))
	assert.Empty(t, idx.ServiceBoundsOverlapping(utils.CalculateBounds(40.58, -122.39, 600)))
}

func TestFlexIndex_ReloadToNonFlexFeedEmptiesTheIndex(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	require.False(t, manager.FlexIndex().IsFlexEmpty())

	manager.SetGtfsURL(models.GetFixturePath(t, "raba.zip"))
	changed, err := manager.ReloadStatic(context.Background())
	require.NoError(t, err)
	require.True(t, changed)

	assert.True(t, manager.FlexIndex().IsFlexEmpty())
}

func TestFlexIndex_ImmutableAccessors(t *testing.T) {
	idx := newFlexTestManager(t, "charlevoix-flex.zip").FlexIndex()
	ids := idx.OnDemandServiceIDsForStop("CC_Ironton_Ferry_West")
	ids[0] = "mutated"
	assert.Equal(t, []string{"CC_CC3"}, idx.OnDemandServiceIDsForStop("CC_Ironton_Ferry_West"), "accessors return copies")
}

func TestFlexIndex_SkippedLocationIsAbsent(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	// Simulate a zone whose locations row was skipped at import for bad
	// geometry while flex_stop_times still references it.
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "DELETE FROM locations WHERE id = 'gaylord'")
	require.NoError(t, err)

	idx, err := buildFlexIndex(ctx, manager.GtfsDB, slog.Default())
	require.NoError(t, err)

	assert.Nil(t, idx.FlexArea("gaylord"))
	assert.ElementsMatch(t, []string{"charlevoix_county", "petoskey"}, idx.ServiceAreaIDs["CC_CC2_med"])
	assert.Equal(t, geo.UnionBounds(idx.FlexArea("charlevoix_county").Bounds, idx.FlexArea("petoskey").Bounds), idx.ServiceBounds["CC_CC2_med"])
}

func TestFlexIndex_CorruptGeometryIsSkipped(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "UPDATE locations SET geometry = 'not geojson' WHERE id = 'gaylord'")
	require.NoError(t, err)

	idx, err := buildFlexIndex(ctx, manager.GtfsDB, slog.Default())
	require.NoError(t, err)

	assert.Nil(t, idx.FlexArea("gaylord"))
	assert.Len(t, idx.Areas, 3)
	assert.ElementsMatch(t, []string{"charlevoix_county", "petoskey"}, idx.ServiceAreaIDs["CC_CC2_med"])
}

func TestFlexIndex_UnchangedReloadKeepsIndexWithoutRebuilding(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	before := manager.FlexIndex()
	require.False(t, before.IsFlexEmpty())
	// A rebuild would now fail, so keeping the index proves none was attempted.
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "DROP TABLE ondemand_stop_services")
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(ctx)
	require.NoError(t, err, "an on-demand index failure must not fail the reload")
	require.False(t, changed)

	assert.Same(t, before, manager.FlexIndex())
}

func TestFlexIndex_BuildFailurePublishesNoIndex(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "DROP TABLE ondemand_stop_services")
	require.NoError(t, err)

	assert.Nil(t, manager.nextFlexIndex(ctx, true, slog.Default()))
}

func TestFlexIndex_UnchangedReloadRetriesAfterFailedBuild(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	manager.flexIndex = nil // as left by a failed build

	changed, err := manager.ReloadStatic(ctx)
	require.NoError(t, err)
	require.False(t, changed)

	assert.False(t, manager.FlexIndex().IsFlexEmpty(), "unchanged data still rebuilds a missing index")
}

func TestFlexIndex_UnsetManagerIndexIsEmpty(t *testing.T) {
	idx := (&Manager{}).FlexIndex()
	require.NotNil(t, idx)
	assert.True(t, idx.IsFlexEmpty())
}

func TestFlexIndex_RowsForUnknownServicesAreIgnored(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	for _, statement := range []string{
		"DELETE FROM ondemand_rules WHERE service_id = 'CC2_med'",
		"DELETE FROM ondemand_services WHERE id = 'CC2_med'",
		"INSERT INTO ondemand_stop_services (stop_id, service_id) VALUES ('CC_Ironton_Ferry_West', 'ghost')",
	} {
		_, err := manager.GtfsDB.DB.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}

	idx, err := buildFlexIndex(ctx, manager.GtfsDB, slog.Default())
	require.NoError(t, err)

	assert.NotContains(t, idx.ServiceAreaIDs, "CC_CC2_med")
	assert.Equal(t, []string{"CC_CC3"}, idx.OnDemandServiceIDsForStop("CC_Ironton_Ferry_West"))
	assert.Len(t, idx.ServiceStops["CC_CC3"], 2)
}

func TestFlexIndex_WarnsOnceForRuleCalendarsWithNoService(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	for _, statement := range []string{
		"UPDATE calendar SET monday = 0, tuesday = 0, wednesday = 0, thursday = 0, friday = 0, saturday = 0, sunday = 0 WHERE id = 'sat'",
		"DELETE FROM calendar_dates WHERE service_id = 'sat' AND exception_type = 1",
	} {
		_, err := manager.GtfsDB.DB.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	var logs bytes.Buffer

	_, err := buildFlexIndex(ctx, manager.GtfsDB, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)

	warning := "service_id=CC1 gtfs_service_id=sat"
	assert.Equal(t, 1, strings.Count(logs.String(), warning), logs.String())
	assert.NotContains(t, logs.String(), "gtfs_service_id=mon-tues-wed-thurs-fri")
}

func TestFlexIndex_WarnsOnceForPriorNoticeServiceWithNoBaseCalendar(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	for _, statement := range []string{
		"UPDATE booking_rules SET prior_notice_service_id = 'ghost' WHERE id = (SELECT MIN(id) FROM booking_rules)",
		"UPDATE booking_rules SET prior_notice_service_id = 'sat' WHERE id = (SELECT MAX(id) FROM booking_rules)",
	} {
		_, err := manager.GtfsDB.DB.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	var logs bytes.Buffer

	_, err := buildFlexIndex(ctx, manager.GtfsDB, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)

	assert.Equal(t, 1, strings.Count(logs.String(), "prior_notice_service_id=ghost"), logs.String())
	assert.NotContains(t, logs.String(), "prior_notice_service_id=sat", "a service with a base calendar resolves")
}

func TestReloadStatic_PublishesETagWithIndex(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	served := manager.GetSystemETag()
	require.NotEmpty(t, served)

	// A database that has moved on does not change the ETag until a reload
	// publishes it alongside the index built from that database.
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "UPDATE import_metadata SET file_hash = 'next-feed-hash'")
	require.NoError(t, err)
	assert.Equal(t, served, manager.GetSystemETag())

	// The mismatched hash makes the reload reimport the feed, then publish the
	// resulting hash with the rebuilt index.
	_, err = manager.ReloadStatic(ctx)
	require.NoError(t, err)
	assert.Equal(t, readSystemETag(ctx, manager.GtfsDB), manager.GetSystemETag())
	assert.Equal(t, served, manager.GetSystemETag(), "the same feed reimported keeps its hash")
}

func TestReloadStatic_FailedIndexBuildPublishesItsOwnETag(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	feedETag := manager.GetSystemETag()
	require.NotEmpty(t, feedETag)
	manager.flexIndex = nil // forces a rebuild on the unchanged reload
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "ALTER TABLE ondemand_stop_services RENAME TO hidden_stop_services")
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(ctx)
	require.NoError(t, err)
	require.False(t, changed)
	degraded := manager.GetSystemETag()
	assert.NotEmpty(t, degraded, "responses built without the index keep conditional requests")
	assert.NotEqual(t, feedETag, degraded, "responses built without the index must not carry the feed's ETag")

	// The next reload of the same feed rebuilds the index and restores the
	// feed's ETag, so clients holding the degraded tag get the full body.
	_, err = manager.GtfsDB.DB.ExecContext(ctx, "ALTER TABLE hidden_stop_services RENAME TO ondemand_stop_services")
	require.NoError(t, err)
	_, err = manager.ReloadStatic(ctx)
	require.NoError(t, err)
	assert.Equal(t, feedETag, manager.GetSystemETag())
}

func TestNoOnDemandIndexETag(t *testing.T) {
	assert.Equal(t, `W/"abc-no-ondemand"`, noOnDemandIndexETag(`W/"abc"`))
	assert.Empty(t, noOnDemandIndexETag(""), "no feed ETag stays untagged")
}

func TestFlexIndex_PointerToUnstoredStopKeepsPointer(t *testing.T) {
	manager := newFlexTestManager(t, "charlevoix-flex.zip")
	ctx := context.Background()
	// A rule-referenced stop that was never stored, as when the feed gives it
	// no coordinates.
	_, err := manager.GtfsDB.DB.ExecContext(ctx, "INSERT INTO ondemand_stop_services (stop_id, service_id) VALUES ('unstored', 'CC3')")
	require.NoError(t, err)

	idx, err := buildFlexIndex(ctx, manager.GtfsDB, slog.Default())
	require.NoError(t, err)

	assert.Equal(t, []string{"CC_CC3"}, idx.OnDemandServiceIDsForStop("unstored"), "the pointer survives without coordinates")
	assert.Len(t, idx.ServiceStops["CC_CC3"], 2, "but the stop adds no point to match against")
}
