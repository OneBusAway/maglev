package restapi

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// tripsForRouteTestClock is the clock used by the synthetic-fixture tests below.
// The fixture inserts a trip with stop_times at 11:55 and 12:05, so a clock at
// 12:00 falls inside the handler's (-30min/+10min) active window.
var tripsForRouteTestClock = time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

// afterMidnightClock is 00:30 UTC on 2025-06-13 — after midnight.
// Used by the overnight interline fixture where the previous day's trips
// (23:30–24:30) are active but today's (23:00–23:30) are not.
var afterMidnightClock = time.Date(2025, 6, 13, 0, 30, 0, 0, time.UTC)

// loopRouteClock is 10:15 UTC on 2025-06-12 — used by the looping-route
// and gap-case fixtures.
var loopRouteClock = time.Date(2025, 6, 12, 10, 15, 0, 0, time.UTC)

// layoverClock falls between both pairs of trips in layoverFiles: neither
// block has a trip whose own scheduled span contains 10:00.
var layoverClock = time.Date(2025, 6, 12, 10, 0, 0, 0, time.UTC)

// duplicatedTripClock is inside tfr-trip-b's running window (11:15–11:45) but
// before the base trip's active window (11:55–12:05), so only the DUPLICATED
// fallback can resolve the base trip.
var duplicatedTripClock = time.Date(2025, 6, 12, 11, 30, 0, 0, time.UTC)

// blockSequenceClock is 09:50 UTC on 2025-06-12, when the middle trip of the
// block-sequence fixture (tfr-trip-2, 09:35–10:05) is active.
var blockSequenceClock = time.Date(2025, 6, 12, 9, 50, 0, 0, time.UTC)

const (
	tripsForRouteAgencyID = "tfr-agency"
	tripsForRouteRouteID  = "tfr-route"
	tripsForRouteTripID   = "tfr-trip"
	tripsForRouteStop1ID  = "tfr-stop1"
	tripsForRouteStop2ID  = "tfr-stop2"
	tripsForRouteHeadsign = "Test Headsign"
	// Vehicle GPS position injected via the real-time feed, distinct from the
	// fixture stops so status.position reflects the vehicle, not a stop.
	tripsForRouteRealtimeLat = 37.7885
	tripsForRouteRealtimeLon = -122.3962
	orphanRouteAgencyID      = "tfr-agency-x"
	orphanRouteID            = "tfr-route-x"
	orphanTripID             = "tfr-trip-x"

	tfrAgencyB = "tfr-agency-b"
)

// createTestApiWithGTFSFixture builds a RestAPI backed by an in-memory GTFS
// dataset from the given file-content map. This eliminates the duplicated
// boilerplate across the various per-scenario fixture builders.
func createTestApiWithGTFSFixture(t *testing.T, c clock.Clock, zipName string, files map[string]string, feeds ...internalgtfs.RTFeedConfig) *RestAPI {
	t.Helper()
	ctx := context.Background()

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	zipPath := filepath.Join(t.TempDir(), zipName)
	require.NoError(t, os.WriteFile(zipPath, buf.Bytes(), 0600))

	gtfsConfig := internalgtfs.Config{GtfsURL: zipPath, GTFSDataPath: ":memory:", RTFeeds: feeds}
	gtfsManager, err := internalgtfs.InitGTFSManager(ctx, gtfsConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gtfsManager.Shutdown(context.Background()) })

	dirCalc := internalgtfs.NewAdvancedDirectionCalculator(gtfsManager.GtfsDB.Queries)

	application := &app.Application{
		Config: appconf.Config{
			Env:       appconf.EnvFlagToEnvironment("test"),
			ApiKeys:   []string{"TEST"},
			RateLimit: 100,
		},
		GtfsConfig:          gtfsConfig,
		GtfsManager:         gtfsManager,
		DirectionCalculator: dirCalc,
		Clock:               c,
	}

	api := NewRestAPI(application)
	t.Cleanup(api.Shutdown)
	return api
}

// --- Fixture file maps ---

func basicTripsForRouteFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "," + tripsForRouteHeadsign + ",0,tfr-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripsForRouteTripID + ",11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			tripsForRouteTripID + ",12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n",
	}
}

func interlineFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-trip-a,Headsign A,0,tfr-interline\n" +
			"tfr-route-otr,tfr-svc,tfr-trip-b,Headsign B,0,tfr-interline\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-trip-a,11:20:00,11:20:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-a,11:50:00,11:50:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-trip-b,11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-b,12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// sharedBlockTripIndexFiles puts trips from two unrelated routes and blocks
// into the same block_trip_index: the index builder groups by service ID and
// first stop, not by route. Only tfr-target-block should be selected when the
// endpoint is queried for tripsForRouteRouteID.
func sharedBlockTripIndexFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-target-trip,Target,0,tfr-target-block\n" +
			"tfr-route-otr,tfr-svc,tfr-unrelated-trip,Unrelated,0,tfr-unrelated-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-target-trip,11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-target-trip,12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-unrelated-trip,11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-unrelated-trip,12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// twoServiceIDsInterlineFiles models a block whose active (other-route) trip
// and queried-route trip run under two different service_ids that are both
// active on the same calendar day (unlike overnightInterlineFiles, this isn't
// a midnight split). GTFS allows more than one service_id to be active on a
// given date, and nothing requires a block's trips to share one literal
// service_id, so this doesn't require special calendar handling to trigger.
func twoServiceIDsInterlineFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-a,1,1,1,1,1,1,1,20240101,20991231\n" +
			"tfr-svc-b,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-a,tfr-trip-a,Headsign A,0,tfr-interline\n" +
			"tfr-route-otr,tfr-svc-b,tfr-trip-b,Headsign B,0,tfr-interline\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-trip-a,11:20:00,11:20:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-a,11:50:00,11:50:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-trip-b,11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-b,12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n",
	}
}

func overnightInterlineFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-yest-a,Headsign A,0,tfr-overnight\n" +
			"tfr-route-otr,tfr-svc-yest,tfr-yest-b,Headsign B,0,tfr-overnight\n" +
			tripsForRouteRouteID + ",tfr-svc-today,tfr-today-a,Headsign A,0,tfr-overnight\n" +
			"tfr-route-otr,tfr-svc-today,tfr-today-b,Headsign B,0,tfr-overnight\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-yest-a,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-a,24:10:00,24:10:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-yest-b,23:55:00,23:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-b,24:45:00,24:45:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-today-a,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-today-a,23:30:00,23:30:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-today-b,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-today-b,23:30:00,23:30:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// crossAgencyInterlineFiles models an interlined block whose active trip
// belongs to a second agency in a different timezone: at 00:30 UTC on
// 2025-06-13 (17:30 PDT on 2025-06-12), the active trip tfr-xb runs under
// the 2025-06-12 service in America/Los_Angeles while the queried-route trip
// tfr-xa runs under the 2025-06-13 service in UTC. tfr-xa's service is active
// on both dates, providing queried-route evidence for the previous service day
// as well as today.
func crossAgencyInterlineFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n" +
			tfrAgencyB + ",Other Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tfrAgencyB + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,1,1,0,0,20250612,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-today,tfr-xa,Headsign A,0,tfr-xblock\n" +
			"tfr-route-otr,tfr-svc-yest,tfr-xb,Headsign B,0,tfr-xblock\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-xa,00:05:00,00:05:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-xa,00:25:00,00:25:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-xb,17:00:00,17:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-xb,18:00:00,18:00:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// TestTripsForRouteHandler_CrossAgencyInterlinedBlock verifies that an entry
// whose active trip belongs to a different agency in another timezone uses
// the per-agency service day: the entry's serviceDate and schedule timezone
// follow the queried-route trip's agency (UTC, 2025-06-13), while the
// status's serviceDate follows the active trip's agency (America/Los_Angeles,
// 2025-06-12). It also verifies that the unique combined stopIDs for both agencies
// correctly resolves in references.stops.
func TestTripsForRouteHandler_CrossAgencyInterlinedBlock(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-cross-agency.zip", crossAgencyInterlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]

	t.Run("uses correct per-agency service day", func(t *testing.T) {
		expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-xa")
		assert.Equal(t, expectedTripID, entry.TripId)
		require.NotNil(t, entry.Schedule)
		assert.Equal(t, "UTC", entry.Schedule.TimeZone)
		assert.Equal(t, time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.ServiceDate)
		require.NotNil(t, entry.Status)
		expectedActiveTripID := utils.FormCombinedID(tfrAgencyB, "tfr-xb")
		assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
		laLoc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)
		assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, laLoc).UnixMilli(), entry.Status.ServiceDate.UnixMilli())
	})

	t.Run("references contain combined stop IDs for queried and cross agencies", func(t *testing.T) {
		refStops := model.Data.References.Stops
		require.Len(t, refStops, 3, fmt.Sprintf("expected 3 stop references, got %d", len(refStops)))

		// At 17:30 PDT tfr-xb is halfway between its stops, so by Java's tie
		// rule the status's closest and next stops are both its second stop.
		expectedStopIDs := map[string]bool{
			utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop1ID): true,
			utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop2ID): true,
			utils.FormCombinedID(tfrAgencyB, tripsForRouteStop2ID):            true,
		}
		recvdStopsByID := make(map[string]models.Stop)

		// we shouldn't receive a stop apart from the expected stops.
		for _, stop := range refStops {
			assert.True(t, expectedStopIDs[stop.ID], "unexpected stop reference %q", stop.ID)
			recvdStopsByID[stop.ID] = stop
		}

		// ensure that all expected stop IDs are present in the received stops
		require.Len(t, recvdStopsByID, len(expectedStopIDs), fmt.Sprintf("expected %d stop references, got %d", len(expectedStopIDs), len(recvdStopsByID)))

		for _, stopTime := range entry.Schedule.StopTimes {
			assert.Contains(t, recvdStopsByID, stopTime.StopID,
				"schedule stop %q must resolve in references.stops", stopTime.StopID)
		}

		for _, stopID := range []string{entry.Status.ClosestStop, entry.Status.NextStop} {
			assert.Contains(t, recvdStopsByID, stopID,
				"status stop %q must resolve in references.stops", stopID)
		}

		// combined stopIDs for both agencies on the same bare stop ID should have the same
		// stop-specific data
		for _, bareID := range []string{tripsForRouteStop2ID} {
			scheduledTripStopID := utils.FormCombinedID(tripsForRouteAgencyID, bareID)
			activeTripStopID := utils.FormCombinedID(tfrAgencyB, bareID)
			scheduledTripStop := recvdStopsByID[scheduledTripStopID]
			activeTripStop := recvdStopsByID[activeTripStopID]

			// clear the agency-specific values and assert the stop-specific
			// values are equal
			scheduledTripStop.ID, scheduledTripStop.Parent = "", ""
			activeTripStop.ID, activeTripStop.Parent = "", ""

			assert.Equal(t, scheduledTripStop, activeTripStop,
				"shared stop %q should have the same data for both agency-qualified IDs", bareID)
		}
	})
}

// At 00:30 UTC an LA trip timed 24:00-25:00 has not started, since it is only 17:30 in Los Angeles.
func TestTripsForRouteHandler_CrossAgencyTripNotStartedInItsOwnZone(t *testing.T) {
	files := crossAgencyInterlineFiles()
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"tfr-xa,00:05:00,00:05:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-xa,00:25:00,00:25:00," + tripsForRouteStop2ID + ",2\n" +
		"tfr-xb,24:00:00,24:00:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-xb,25:00:00,25:00:00," + tripsForRouteStop2ID + ",2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-cross-agency-not-started.zip", files)
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.List)
}

// laggingZoneInterlineFiles puts the route's agency in Los Angeles, a day behind the UTC agency running the active trip.
func laggingZoneInterlineFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,America/Los_Angeles\n" +
			tfrAgencyB + ",Other Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tfrAgencyB + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-la,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-utc,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-la,tfr-lz-a,Headsign A,0,tfr-lz-block\n" +
			"tfr-route-otr,tfr-svc-utc,tfr-lz-b,Headsign B,0,tfr-lz-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-lz-a,17:05:00,17:05:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-lz-a,17:20:00,17:20:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-lz-b,00:25:00,00:25:00," + tripsForRouteStop2ID + ",1\n" +
			"tfr-lz-b,00:45:00,00:45:00," + tripsForRouteStop1ID + ",2\n",
	}
}

func TestTripsForRouteHandler_InterlinedAgencyAheadOfRouteAgency(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-lagging-zone.zip", laggingZoneInterlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-lz-a"), entry.TripId)
	laLoc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, laLoc).UnixMilli(), entry.ServiceDate)
	require.NotNil(t, entry.Status)
	assert.Equal(t, utils.FormCombinedID(tfrAgencyB, "tfr-lz-b"), entry.Status.ActiveTripID)
	assert.Equal(t, time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.Status.ServiceDate.UnixMilli())
}

func loopingRouteFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-loop-a,Headsign A,0,tfr-loop-block\n" +
			"tfr-route-otr,tfr-svc,tfr-loop-b,Headsign B,0,tfr-loop-block\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-loop-c,Headsign C,0,tfr-loop-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-loop-a,09:00:00,09:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-loop-a,09:45:00,09:45:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-loop-b,10:00:00,10:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-loop-b,10:30:00,10:30:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-loop-c,10:30:00,10:30:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-loop-c,11:15:00,11:15:00," + tripsForRouteStop2ID + ",2\n",
	}
}

func gapFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-gap-a,Headsign A,0,tfr-gap-block\n" +
			"tfr-route-otr,tfr-svc,tfr-gap-b,Headsign B,0,tfr-gap-block\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-gap-c,Headsign C,0,tfr-gap-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-gap-a,09:30:00,09:30:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-gap-a,09:50:00,09:50:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-gap-b,10:00:00,10:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-gap-b,10:30:00,10:30:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-gap-c,10:35:00,10:35:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-gap-c,10:50:00,10:50:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// layoverFiles contains two blocks that are between trips at layoverClock.
// One pair shares a terminal, while the other ends and begins at different
// stops (a deadhead/repositioning gap that the block_layover table does not
// index). Both blocks still have a route trip inside the endpoint's window.
func layoverFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n" +
			"tfr-stop3,Stop Three,37.7949,-122.3994\n" +
			"tfr-stop4,Stop Four,37.8049,-122.3894\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id,shape_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-same-prev,Same Previous,0,tfr-same-block,tfr-same-prev-shape\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-same-next,Same Next,0,tfr-same-block,\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-diff-prev,Different Previous,0,tfr-diff-block,\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-diff-next,Different Next,0,tfr-diff-block,\n",
		// The previous trip's shape continues past its final stop. Halfway through
		// the layover, Java's distance-along-block rule therefore still selects
		// the previous trip; the shapeless different-terminal pair selects next.
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"tfr-same-prev-shape,37.7749,-122.4194,1\n" +
			"tfr-same-prev-shape,37.7849,-122.4094,2\n" +
			"tfr-same-prev-shape,37.7949,-122.3994,3\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-same-prev,09:30:00,09:30:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-same-prev,09:50:00,09:50:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-same-next,10:10:00,10:10:00," + tripsForRouteStop2ID + ",1\n" +
			"tfr-same-next,10:30:00,10:30:00," + tripsForRouteStop1ID + ",2\n" +
			"tfr-diff-prev,09:35:00,09:35:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-diff-prev,09:55:00,09:55:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-diff-next,10:15:00,10:15:00,tfr-stop3,1\n" +
			"tfr-diff-next,10:35:00,10:35:00,tfr-stop4,2\n",
	}
}

// crossDayBlockReuseFiles reuses block_id "tfr-overnight" for two otherwise
// unrelated service_ids on consecutive calendar days, and deliberately gives
// today's occurrence (tfr-today-a) a time-of-day closer to the active trip's
// midpoint than yesterday's actual match (tfr-yest-a). Yesterday's match still
// overlaps the endpoint window so the block legitimately qualifies. This
// defeats a pure nearest-midpoint search across all same-block candidates and
// requires preferring same-service_id candidates first.
func crossDayBlockReuseFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-yest-a,Headsign A,0,tfr-overnight\n" +
			"tfr-route-otr,tfr-svc-yest,tfr-yest-b,Headsign B,0,tfr-overnight\n" +
			tripsForRouteRouteID + ",tfr-svc-today,tfr-today-a,Headsign A,0,tfr-overnight\n" +
			"tfr-route-otr,tfr-svc-today,tfr-today-b,Headsign B,0,tfr-overnight\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			// yest-a: mid 24:02:30 — the correct in-window match, but farther
			// from yest-b's midpoint than the unrelated today-a occurrence.
			"tfr-yest-a,24:00:00,24:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-a,24:05:00,24:05:00," + tripsForRouteStop2ID + ",2\n" +
			// yest-b (active): mid 24:25.
			"tfr-yest-b,24:05:00,24:05:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-b,24:45:00,24:45:00," + tripsForRouteStop2ID + ",2\n" +
			// today-a: mid 24:25 — numerically identical to yest-b's mid, despite
			// being an unrelated trip from a different calendar day's block.
			"tfr-today-a,24:20:00,24:20:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-today-a,24:30:00,24:30:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-today-b,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-today-b,23:30:00,23:30:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// asymmetricCrossDayBlockReuseFiles reuses one block ID for a queried-route
// trip today and an unrelated other-route trip yesterday. The previous-day
// trip must not be selected without previous-day evidence for the queried
// route, even though it is active at the requested wall-clock time.
func asymmetricCrossDayBlockReuseFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-today,tfr-today-only,Today,0,tfr-reused-block\n" +
			"tfr-route-otr,tfr-svc-yest,tfr-yest-unrelated,Yesterday,0,tfr-reused-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-today-only,00:20:00,00:20:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-today-only,00:40:00,00:40:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-yest-unrelated,24:20:00,24:20:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-unrelated,24:40:00,24:40:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// overnightFiles models a single null-block trip that runs past midnight:
// tfr-yest-a on service tfr-svc-yest (Thursday 2025-06-12 only) with stop
// times 23:00–24:45. At afterMidnightClock the trip is still running but
// belongs to the previous service day, exercising the prevServiceIDs path.
func overnightFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		// Empty block_id: the trip is found via the null-block path.
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-yest-a," + tripsForRouteHeadsign + ",0,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-yest-a,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-a,24:45:00,24:45:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// duplicatedRealtimeTripFiles is basicTripsForRouteFiles plus tfr-trip-b,
// which runs at duplicatedTripClock so the handler does not early-return; the
// base trip stays inactive to force the DUPLICATED fallback.
func duplicatedRealtimeTripFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "," + tripsForRouteHeadsign + ",0,tfr-block\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-trip-b,Headsign B,0,tfr-block-b\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripsForRouteTripID + ",11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			tripsForRouteTripID + ",12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-trip-b,11:15:00,11:15:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-b,11:45:00,11:45:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// createTestApiWithTripsForRouteAndRealtime boots the trips-for-route fixture
// and injects a DUPLICATED real-time vehicle with a suffixed trip ID
// (tfr-trip.00060). Injection is synchronous via SetRealTimeVehiclesForTest.
func createTestApiWithTripsForRouteAndRealtime(t *testing.T, c clock.Clock) *RestAPI {
	t.Helper()

	api := createTestApiWithGTFSFixture(t, c, "trips-for-route.zip", duplicatedRealtimeTripFiles())

	vehicleTime := c.Now()
	vehicle := gogtfs.Vehicle{
		ID:        &gogtfs.VehicleID{ID: "dup-veh-1"},
		Timestamp: &vehicleTime,
		Trip: &gogtfs.Trip{
			ID: gogtfs.TripID{
				ID:                   tripsForRouteTripID + ".00060",
				RouteID:              tripsForRouteRouteID,
				ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
			},
		},
	}
	api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{vehicle})

	return api
}

// createTestApiWithScheduledRealtimePosition builds a RestAPI from the
// trips-for-route fixture plus a SCHEDULED real-time vehicle with a GPS
// position, injected through the MockAddVehicleWithOptions helper.
func createTestApiWithScheduledRealtimePosition(t *testing.T, c clock.Clock) *RestAPI {
	t.Helper()

	api := createTestApiWithGTFSFixture(t, c, "trips-for-route.zip", basicTripsForRouteFiles())

	vehicleTime := c.Now()
	lat := float32(tripsForRouteRealtimeLat)
	lon := float32(tripsForRouteRealtimeLon)
	api.GtfsManager.MockAddVehicleWithOptions("tfr-veh-1", tripsForRouteTripID, tripsForRouteRouteID,
		internalgtfs.MockVehicleOptions{
			Position: &gogtfs.Position{
				Latitude:  &lat,
				Longitude: &lon,
			},
			Timestamp: &vehicleTime,
		})

	return api
}

// TestTripsForRouteHandler_DuplicatedRealtimeTrip verifies that a DUPLICATED
// real-time trip resolves its inactive base trip via the stripNumericSuffix
// fallback and surfaces it with schedule, status, and reference data.
func TestTripsForRouteHandler_DuplicatedRealtimeTrip(t *testing.T) {
	api := createTestApiWithTripsForRouteAndRealtime(t, clock.NewMockClock(duplicatedTripClock))
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, duplicatedTripClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, 2, model.Version)

	// Only the active static trip and the DUPLICATED trip should appear.
	require.Len(t, model.Data.List, 2, "response should contain the active static trip and the DUPLICATED trip")

	baseTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)
	dupTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID+".00060")

	var dupEntry *models.TripsForRouteListEntry
	for i := range model.Data.List {
		if model.Data.List[i].TripId == dupTripID {
			dupEntry = &model.Data.List[i]
			break
		}
	}
	require.NotNil(t, dupEntry, "the DUPLICATED trip should appear with its suffixed trip ID")

	// Schedule is resolved through the stripNumericSuffix -> base trip fallback.
	require.NotNil(t, dupEntry.Schedule, "DUPLICATED entry should carry the base trip's schedule")
	assert.Equal(t, "UTC", dupEntry.Schedule.TimeZone)
	expectedStopIDs := []string{
		utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop1ID),
		utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop2ID),
	}
	gotStopIDs := make([]string, len(dupEntry.Schedule.StopTimes))
	for i, st := range dupEntry.Schedule.StopTimes {
		gotStopIDs[i] = st.StopID
	}
	assert.Equal(t, expectedStopIDs, gotStopIDs, "stop IDs should match the base trip's schedule in order")

	// DUPLICATED vehicles map to "DUPLICATED"/"in_progress" status, with
	// ActiveTripID set to the vehicle's own suffixed trip ID.
	require.NotNil(t, dupEntry.Status, "includeStatus=true should populate status")
	assert.Equal(t, dupTripID, dupEntry.Status.ActiveTripID)
	assert.Equal(t, "DUPLICATED", dupEntry.Status.Status)
	assert.Equal(t, "in_progress", dupEntry.Status.Phase)

	// The inactive base trip must reach references.trips via the fallback.
	var baseTripRef *models.Trip
	for i := range model.Data.References.Trips {
		if model.Data.References.Trips[i].ID == baseTripID {
			baseTripRef = &model.Data.References.Trips[i]
			break
		}
	}
	require.NotNil(t, baseTripRef, "references.trips should contain the resolved base trip")
	assert.Equal(t, combinedRouteID, baseTripRef.RouteID)
	assert.Equal(t, tripsForRouteHeadsign, baseTripRef.TripHeadsign)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-block"), baseTripRef.BlockID)
}

// TestTripsForRouteHandler_StatusFields verifies the real-time status sub-object
// fields: vehicle position, the -1 occupancy sentinel, and non-null empty
// situationIds/vehicleFeatures slices.
func TestTripsForRouteHandler_StatusFields(t *testing.T) {
	api := createTestApiWithScheduledRealtimePosition(t, clock.NewMockClock(tripsForRouteTestClock))

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, tripsForRouteTestClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)

	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)
	require.Len(t, model.Data.List, 1, "the single fixture trip should be returned")
	entry := model.Data.List[0]
	assert.Equal(t, expectedTripID, entry.TripId)

	require.NotNil(t, entry.Status, "entry should carry a real-time status")

	assert.Equal(t, 0, entry.Status.BlockTripSequence,
		"blockTripSequence should be exactly 0 for this deterministic fixture")

	// GTFS-RT stores coordinates as float32, so compare against the round-tripped value.
	assert.Equal(t, float64(float32(tripsForRouteRealtimeLat)), entry.Status.Position.Lat)
	assert.Equal(t, float64(float32(tripsForRouteRealtimeLon)), entry.Status.Position.Lon)

	assert.Equal(t, -1, entry.Status.OccupancyCount,
		"occupancyCount should reflect the -1 constructor default of NewTripStatus")

	require.NotNil(t, entry.Status.SituationIDs, "situationIds must be a non-null slice")
	assert.Empty(t, entry.Status.SituationIDs, "situationIds should be exactly [] with no situations")

	require.NotNil(t, entry.Status.VehicleFeatures, "vehicleFeatures must be a non-null slice")
	assert.Empty(t, entry.Status.VehicleFeatures, "vehicleFeatures should be exactly [] with no data")

	// SCHEDULED vehicle; Java OBA sets phase "in_progress" on any vehicle fix.
	assert.Equal(t, "SCHEDULED", entry.Status.Status)
	assert.Equal(t, "in_progress", entry.Status.Phase)
}

// blockSequenceFiles models three trips in one block: tfr-trip-1
// (09:00–09:30), tfr-trip-2 (09:35–10:05), and tfr-trip-3 (10:10–10:40). At
// blockSequenceClock only tfr-trip-2 is active; its schedule references the
// adjacent block trips, which are not part of the handler's fetched trips.
func blockSequenceFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-trip-1,Headsign 1,0,tfr-seq-block\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-trip-2,Headsign 2,0,tfr-seq-block\n" +
			tripsForRouteRouteID + ",tfr-svc,tfr-trip-3,Headsign 3,0,tfr-seq-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-trip-1,09:00:00,09:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-1,09:30:00,09:30:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-trip-2,09:35:00,09:35:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-2,10:05:00,10:05:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-trip-3,10:10:00,10:10:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-trip-3,10:40:00,10:40:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// overnightBlockFiles models two trips in block tfr-overnight on service
// tfr-svc-yest (Thursday 2025-06-12 only): tfr-yest-a (23:00–24:10) links the
// block via the previous-day window, while tfr-yest-b (23:55–24:45) is the
// active trip at afterMidnightClock. Both trips run past midnight into
// Friday, so the block-selected entry belongs to Thursday's service day.
func overnightBlockFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-yest-a,Headsign A,0,tfr-overnight\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-yest-b,Headsign B,0,tfr-overnight\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-yest-a,23:00:00,23:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-a,24:10:00,24:10:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-yest-b,23:55:00,23:55:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-yest-b,24:45:00,24:45:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// activeReusedBlockFiles models two simultaneously active runs whose service
// days reuse the same block ID: today's trip runs from 00:00–01:00, while
// yesterday's trip runs from 24:00–25:00. Both represent distinct vehicles at
// afterMidnightClock and must survive service-day-scoped block deduplication.
func activeReusedBlockFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-today,0,0,0,0,1,0,0,20250613,20250613\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-active-yest,Yesterday,0,tfr-reused-block\n" +
			tripsForRouteRouteID + ",tfr-svc-today,tfr-active-today,Today,0,tfr-reused-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-active-yest,24:00:00,24:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-active-yest,25:00:00,25:00:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-active-today,00:00:00,00:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-active-today,01:00:00,01:00:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// nullBlockDailyCrossMidnightFiles models a null-block trip running 00:30–24:30
// under a daily service: its window overlaps both days' discovery windows.
func nullBlockDailyCrossMidnightFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-daily,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		// Empty block_id: the trip is found via the null-block path.
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-daily,tfr-dup-base," + tripsForRouteHeadsign + ",0,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-dup-base,00:30:00,00:30:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-dup-base,24:30:00,24:30:00," + tripsForRouteStop2ID + ",2\n",
	}
}

// orphanStopRouteFiles models a stop served by a route no returned trip runs
// on: tfr-trip (the queried route, tfr-agency) is active at the pinned clock,
// while orphanTripID (orphanRouteID, owned by a second agency) served the same
// stops hours earlier and shares no block, so neither it, its route, nor its
// agency appears among the entries or their trips. The stop references still
// name orphanRouteID in their routeIds, so both that route and its agency must
// resolve in the references block.
func orphanStopRouteFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n" +
			orphanRouteAgencyID + ",Other Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			orphanRouteID + "," + orphanRouteAgencyID + ",XR,Orphan Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "," + tripsForRouteHeadsign + ",0,tfr-block\n" +
			orphanRouteID + ",tfr-svc," + orphanTripID + ",Orphan Headsign,0,tfr-block-x\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripsForRouteTripID + ",11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
			tripsForRouteTripID + ",12:05:00,12:05:00," + tripsForRouteStop2ID + ",2\n" +
			orphanTripID + ",08:00:00,08:00:00," + tripsForRouteStop1ID + ",1\n" +
			orphanTripID + ",08:10:00,08:10:00," + tripsForRouteStop2ID + ",2\n",
	}
}
func TestTripsForRouteHandler_DifferentRoutes(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name         string
		routeID      string
		minExpected  int
		maxExpected  int
		expectStatus int
	}{
		{
			name:         "Main Route",
			routeID:      combinedRouteID,
			minExpected:  1, // fixture guarantees exactly one active trip.
			maxExpected:  10,
			expectStatus: http.StatusOK,
		},
		{
			name:         "Unknown Route in Known Agency",
			routeID:      utils.FormCombinedID(tripsForRouteAgencyID, "NONEXISTENT_ROUTE"),
			minExpected:  0,
			maxExpected:  0,
			expectStatus: http.StatusOK,
		},
		{
			name:         "Unknown Agency",
			routeID:      utils.FormCombinedID("UNKNOWN_AGENCY", "NONEXISTENT"),
			minExpected:  0,
			maxExpected:  0,
			expectStatus: http.StatusOK,
		},
		{
			name:         "Malformed ID — No Underscore",
			routeID:      "NONEXISTENT",
			minExpected:  0,
			maxExpected:  0,
			expectStatus: http.StatusBadRequest,
		},
		{
			name:         "Empty Route ID",
			routeID:      "",
			minExpected:  0,
			maxExpected:  0,
			expectStatus: http.StatusBadRequest,
		},
	}

	// Pass time explicitly to pin the handler's time window to our fixture.
	timeMs := tripsForRouteTestClock.UnixMilli()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
				tt.routeID, timeMs)

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			assert.Equal(t, tt.expectStatus, resp.StatusCode)
			if tt.expectStatus != http.StatusOK {
				assert.Equal(t, tt.expectStatus, model.Code)
				return
			}

			assert.Equal(t, http.StatusOK, model.Code)
			assert.Equal(t, "OK", model.Text)
			assert.Equal(t, 2, model.Version)
			assert.NotZero(t, model.CurrentTime)
			assert.False(t, model.Data.LimitExceeded)

			assert.GreaterOrEqual(t, len(model.Data.List), tt.minExpected)
			assert.LessOrEqual(t, len(model.Data.List), tt.maxExpected)

			if len(model.Data.List) == 0 {
				return
			}

			expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)
			for i, entry := range model.Data.List {
				assert.Equal(t, expectedTripID, entry.TripId, "list[%d].tripId should be combined ID", i)
				assert.NotZero(t, entry.ServiceDate, "list[%d].serviceDate should be a non-zero unix-ms", i)
				assert.NotNil(t, entry.SituationIds, "list[%d].situationIds should never be null", i)

				require.NotNil(t, entry.Schedule, "list[%d].schedule should be present when includeSchedule=true", i)
				assert.Equal(t, "UTC", entry.Schedule.TimeZone,
					"list[%d].schedule.timeZone should match the agency's timezone", i)
				require.Len(t, entry.Schedule.StopTimes, 2, "list[%d].schedule should have both stop times", i)
				for j, st := range entry.Schedule.StopTimes {
					assert.Contains(t, st.StopID, "_", "list[%d].schedule.stopTimes[%d].stopId should be combined ID", i, j)
					assert.GreaterOrEqual(t, st.DepartureTime.Duration, st.ArrivalTime.Duration,
						"list[%d].schedule.stopTimes[%d] departure must be >= arrival", i, j)
				}

				if entry.Status != nil {
					assert.Contains(t, []string{"scheduled", "in_progress", "completed"}, entry.Status.Phase,
						"list[%d].status.phase should be a known value", i)
					assert.NotEmpty(t, entry.Status.Status, "list[%d].status.status should be set", i)
				}
			}

			refs := model.Data.References
			require.Len(t, refs.Agencies, 1, "response should reference the single fixture agency")
			assert.Equal(t, tripsForRouteAgencyID, refs.Agencies[0].ID)
			require.Len(t, refs.Routes, 1, "response should reference the single fixture route")
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID), refs.Routes[0].ID)
			require.Len(t, refs.Stops, 2, "response should reference both fixture stops when includeSchedule=true")

			expectedStopIDs := make(map[string]bool)
			for _, trip := range model.Data.List {
				if trip.Schedule != nil {
					for _, st := range trip.Schedule.StopTimes {
						expectedStopIDs[st.StopID] = true
					}
				}
			}

			actualStopIDs := make(map[string]bool)
			for _, s := range refs.Stops {
				actualStopIDs[s.ID] = true
			}

			assert.Equal(t, expectedStopIDs, actualStopIDs, "reference stop IDs must exactly match the deduped schedule stop IDs")
		})
	}
}

// TestTripsForRouteWithFrequency verifies active trips in the list carry
// their frequency window (both exact_times variants), on the entry and on the
// schedule, while non-frequency trips leave the field null.
func TestTripsForRouteWithFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)

	// Query at 06:05 UTC: active window [05:35, 06:15] surfaces exactly the
	// two frequency trips (06:00-06:10 and 06:00-06:15); freq-normal-trip
	// departs 08:00 and is outside the window.
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
		combinedRouteID, time.Date(2025, 6, 12, 6, 5, 0, 0, time.UTC).UnixMilli())
	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 2, "window [05:35, 06:15] should surface exactly the two frequency trips")

	for _, entry := range model.Data.List {
		_, entryTripID, err := utils.ExtractAgencyIDAndCodeID(entry.TripId)
		require.NoError(t, err)

		require.NotNil(t, entry.Frequency, "frequency trip %q must carry frequency data", entryTripID)

		exactTimes := 0
		headway := 600 * time.Second
		if entryTripID == freqExactTripID {
			exactTimes = 1
			headway = 1800 * time.Second
		}
		assert.Equal(t, exactTimes, entry.Frequency.ExactTimes)
		assert.Equal(t, headway, entry.Frequency.Headway.Duration)

		// Fixture windows span 06:00-09:00 UTC on the 2025-06-12 service date;
		// compare instants (millis) because ModelTime round-trips in time.Local.
		assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.StartTime.UnixMilli())
		assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.EndTime.UnixMilli())

		require.NotNil(t, entry.Schedule, "schedule should be present when includeSchedule=true")
		require.NotNil(t, entry.Schedule.Frequency, "schedule for frequency trip %q must carry frequency data", entryTripID)
		assert.Equal(t, entry.Frequency.StartTime.UnixMilli(), entry.Schedule.Frequency.StartTime.UnixMilli())
		assert.Equal(t, entry.Frequency.EndTime.UnixMilli(), entry.Schedule.Frequency.EndTime.UnixMilli())
	}

	// Query at 08:05 UTC: active window [07:35, 08:15] surfaces only
	// freq-normal-trip, which must keep frequency null on both entry and
	// schedule.
	url = fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
		combinedRouteID, time.Date(2025, 6, 12, 8, 5, 0, 0, time.UTC).UnixMilli())
	resp, model = callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1, "window [07:35, 08:15] should surface only freq-normal-trip")

	entry := model.Data.List[0]
	_, entryTripID, err := utils.ExtractAgencyIDAndCodeID(entry.TripId)
	require.NoError(t, err)
	assert.Equal(t, freqNormalTripD, entryTripID)
	assert.Nil(t, entry.Frequency, "non-frequency trip must not carry frequency data")
	require.NotNil(t, entry.Schedule)
	assert.Nil(t, entry.Schedule.Frequency, "schedule for non-frequency trip must not carry frequency data")
}

// TestTripsForRouteHandler_TimeOmitted verifies that omitting the time parameter
// correctly falls back to the injected api.Clock to resolve active trips.
func TestTripsForRouteHandler_TimeOmitted(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true", combinedRouteID)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.Equal(t, 2, model.Version)
	// currentTime comes from the API clock, as does the omitted time= lookup.
	assert.Equal(t, tripsForRouteTestClock.UnixMilli(), model.CurrentTime)
	assert.False(t, model.Data.LimitExceeded)
	assert.False(t, model.Data.OutOfRange)
	assert.Empty(t, model.Data.FieldErrors)

	require.Len(t, model.Data.List, 1, "the fixture trip must be active at the pinned clock time")
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)
	assert.Equal(t, expectedTripID, model.Data.List[0].TripId)
	assert.NotZero(t, model.Data.List[0].ServiceDate)
}

// TestTripsForRouteHandler_TimeZeroMeansNow verifies that time=0 is treated as an
// omitted time parameter, as Java does, instead of resolving to 1970-01-01.
func TestTripsForRouteHandler_TimeZeroMeansNow(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	baseURL := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true", combinedRouteID)

	_, omitted := callAPIHandler[TripsForRouteResponse](t, api, baseURL)
	resp, zero := callAPIHandler[TripsForRouteResponse](t, api, baseURL+"&time=0")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, omitted.Data.List, 1, "the fixture trip must be active at the pinned clock time")
	require.Len(t, zero.Data.List, 1, "time=0 must return the same active trips as an omitted time")
	assert.Equal(t, omitted.Data.List[0].TripId, zero.Data.List[0].TripId)
}

// TestTripsForRouteHandler_InvalidTimeParameter verifies that malformed time
// parameter values correctly trigger a 400 Bad Request validation error.
func TestTripsForRouteHandler_InvalidTimeParameter(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name string
		time string
	}{
		{name: "Garbage String", time: "garbage"},
		{name: "Overflowing Epoch", time: "99999999999999999999"},
		{name: "Invalid Calendar Date", time: "2024-13-45"},
		{name: "Date Only YYYY-MM-DD", time: "2026-10-20"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%s",
				combinedRouteID, tt.time)

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, http.StatusBadRequest, model.Code)
			assert.Equal(t, "Invalid field value for field \"time\".", model.Text)
			assert.Equal(t, 2, model.Version)
			require.Contains(t, model.Data.FieldErrors, "time")
			assert.Equal(t, []string{"Invalid field value for field \"time\"."}, model.Data.FieldErrors["time"])
		})
	}
}

func TestTripsForRouteHandler_ScheduleInclusion(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name            string
		includeSchedule bool
	}{
		{name: "With Schedule", includeSchedule: true},
		{name: "Without Schedule", includeSchedule: false},
	}

	timeMs := tripsForRouteTestClock.UnixMilli()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=%v&time=%d",
				combinedRouteID, tt.includeSchedule, timeMs)

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, model.Data.List,
				"fixture guarantees a trip at the pinned clock — without entries the per-entry assertions never fire")
			for i, entry := range model.Data.List {
				if tt.includeSchedule {
					require.NotNil(t, entry.Schedule, "list[%d].schedule should be present when includeSchedule=true", i)
					assert.Equal(t, "UTC", entry.Schedule.TimeZone,
						"list[%d].schedule.timeZone should match the agency's timezone", i)
					require.Len(t, entry.Schedule.StopTimes, 2,
						"list[%d].schedule should have both stop times from the fixture", i)
					for j, st := range entry.Schedule.StopTimes {
						assert.Contains(t, st.StopID, "_",
							"list[%d].schedule.stopTimes[%d].stopId should be combined ID", i, j)
					}
				} else {
					assert.Nil(t, entry.Schedule,
						"list[%d].schedule should be omitted when includeSchedule=false", i)
				}
			}
		})
	}
}

func TestTripsForRouteHandler_TripInclusion(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name            string
		includeTrip     string
		includeSchedule string
		includeStatus   string
		wantTripsLen    int
		wantStatus      int
	}{
		{
			name:            "Include Trip (default)",
			includeTrip:     "",
			includeSchedule: "true",
			includeStatus:   "true",
			wantStatus:      http.StatusOK,
			wantTripsLen:    1,
		},
		{
			name:            "Include Trip Explicit",
			includeTrip:     "true",
			includeSchedule: "true",
			includeStatus:   "true",
			wantStatus:      http.StatusOK,
			wantTripsLen:    1,
		},
		{
			name:            "Exclude Trip But Status Preserves Active Trip",
			includeTrip:     "false",
			includeSchedule: "true",
			includeStatus:   "true",
			wantStatus:      http.StatusOK,
			wantTripsLen:    1,
		},
		{
			name:            "Exclude Trip And Exclude Status Yields Zero Trips",
			includeTrip:     "false",
			includeSchedule: "true",
			includeStatus:   "false",
			wantStatus:      http.StatusOK,
			wantTripsLen:    0,
		},
		{
			name:            "No Schedule But Still Include Trip",
			includeTrip:     "",
			includeSchedule: "false",
			includeStatus:   "true",
			wantStatus:      http.StatusOK,
			wantTripsLen:    1,
		},
		{
			name:            "Exclude Trip (Uppercase FALSE) With Status Preserved",
			includeTrip:     "FALSE",
			includeSchedule: "true",
			includeStatus:   "true",
			wantStatus:      http.StatusOK,
			wantTripsLen:    1,
		},
		{
			name:            "Reject Trip (Numeric 0)",
			includeTrip:     "0",
			includeSchedule: "true",
			includeStatus:   "true",
			wantStatus:      http.StatusBadRequest,
			wantTripsLen:    0,
		},
	}

	timeMs := tripsForRouteTestClock.UnixMilli()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=%s&includeStatus=%s&time=%d",
				combinedRouteID, tt.includeSchedule, tt.includeStatus, timeMs)
			if tt.includeTrip != "" {
				url += "&includeTrip=" + tt.includeTrip
			}

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			require.Equal(t, tt.wantStatus, resp.StatusCode)
			if tt.wantStatus != http.StatusOK {
				return
			}
			require.NotEmpty(t, model.Data.List,
				"fixture guarantees a trip at the pinned clock")
			assert.NotNil(t, model.Data.References.Trips,
				"references.trips should serialize as [], not null")
			assert.Equal(t, tt.wantTripsLen, len(model.Data.References.Trips),
				"references.trips should have the expected number of entries")

			for i, entry := range model.Data.List {
				assert.NotEmpty(t, entry.TripId,
					"list[%d].tripId should always be present regardless of includeTrip", i)
			}
		})
	}
}

func TestTripsForRouteHandlerWithMalformedID(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())

	endpoint := "/api/where/trips-for-route/1110.json?key=TEST"

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestTripsForRouteHandler_ReferencesInclusion(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name              string
		includeReferences string
		wantRefsPopulated bool
	}{
		{
			name:              "Include References (default)",
			includeReferences: "",
			wantRefsPopulated: true,
		},
		{
			name:              "Include References Explicit",
			includeReferences: "true",
			wantRefsPopulated: true,
		},
		{
			name:              "Exclude References",
			includeReferences: "false",
			wantRefsPopulated: false,
		},
	}

	timeMs := tripsForRouteTestClock.UnixMilli()

	baselineURL := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d", combinedRouteID, timeMs)
	_, baselineModel := callAPIHandler[TripsForRouteResponse](t, api, baselineURL)
	expectedList := baselineModel.Data.List

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
				combinedRouteID, timeMs)
			if tt.includeReferences != "" {
				url += "&includeReferences=" + tt.includeReferences
			}

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, expectedList, model.Data.List, "data.list should remain exactly the same regardless of includeReferences flag")
			require.NotEmpty(t, model.Data.List,
				"fixture guarantees a trip at the pinned clock")

			if tt.wantRefsPopulated {
				assert.NotEmpty(t, model.Data.References.Agencies,
					"references.agencies should be populated")
				assert.NotEmpty(t, model.Data.References.Routes,
					"references.routes should be populated")
				assert.NotEmpty(t, model.Data.References.Trips,
					"references.trips should be populated")
				assert.NotEmpty(t, model.Data.References.Stops,
					"references.stops should be populated when includeSchedule=true")
			} else {
				assert.NotNil(t, model.Data.References.Agencies, "references.agencies should be non-nil")
				assert.Empty(t, model.Data.References.Agencies, "references.agencies should be empty")
				assert.NotNil(t, model.Data.References.Routes, "references.routes should be non-nil")
				assert.Empty(t, model.Data.References.Routes, "references.routes should be empty")
				assert.NotNil(t, model.Data.References.Trips, "references.trips should be non-nil")
				assert.Empty(t, model.Data.References.Trips, "references.trips should be empty")
				assert.NotNil(t, model.Data.References.Stops, "references.stops should be non-nil")
				assert.Empty(t, model.Data.References.Stops, "references.stops should be empty")
			}
		})
	}
}

func TestTripsForRouteHandler_ReferencesInclusion_EmptyList(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	outOfServiceTimeMs := tripsForRouteTestClock.Add(12 * time.Hour).UnixMilli()

	tests := []struct {
		name              string
		includeReferences string
	}{
		{
			name:              "Empty List - Include References Explicit",
			includeReferences: "true",
		},
		{
			name:              "Empty List - Exclude References",
			includeReferences: "false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
				combinedRouteID, outOfServiceTimeMs)

			if tt.includeReferences != "" {
				url += "&includeReferences=" + tt.includeReferences
			}

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)

			require.Empty(t, model.Data.List, "fixture should guarantee NO trips at this out-of-service time")

			assert.NotNil(t, model.Data.References.Agencies, "references.agencies should be non-nil")
			assert.Empty(t, model.Data.References.Agencies, "references.agencies should be empty")
			assert.NotNil(t, model.Data.References.Routes, "references.routes should be non-nil")
			assert.Empty(t, model.Data.References.Routes, "references.routes should be empty")
			assert.NotNil(t, model.Data.References.Trips, "references.trips should be non-nil")
			assert.Empty(t, model.Data.References.Trips, "references.trips should be empty")
			assert.NotNil(t, model.Data.References.Stops, "references.stops should be non-nil")
			assert.Empty(t, model.Data.References.Stops, "references.stops should be empty")
		})
	}
}

// TestTripsForRouteHandler_StatusStopsAreReferenced tests for when includeSchedule=false.
// In this scenario, there are no stop times on schedule to resolve on references.stops,
// so closestStop and nextStop on statuses are the whole of what references.stops has to resolve.
func TestTripsForRouteHandler_StatusStopsAreReferenced(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	require.Eventually(t, func() bool {
		return len(api.GtfsManager.GetRealTimeVehicles()) > 0
	}, 10*time.Second, 20*time.Millisecond, "real-time vehicles never loaded")

	// pin the handler's window explicitly. Midday Pacific on a weekday inside the RABA
	// fixture's calendar range, when its trips are running.
	queryTime := time.Date(2025, 6, 12, 19, 0, 0, 0, time.UTC)
	url := fmt.Sprintf("/api/where/trips-for-route/25_151.json?key=TEST&includeSchedule=false&includeStatus=true&time=%d",
		queryTime.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so status stop references can be asserted")

	referenced := make(map[string]bool, len(model.Data.References.Stops))
	for _, stop := range model.Data.References.Stops {
		referenced[stop.ID] = true
	}

	sawStatusStop := false
	for _, entry := range model.Data.List {
		assert.Nil(t, entry.Schedule, "includeSchedule=false should leave the schedule out")
		if entry.Status == nil {
			continue
		}
		for _, stopID := range []string{entry.Status.ClosestStop, entry.Status.NextStop} {
			if stopID == "" {
				continue
			}
			sawStatusStop = true
			assert.True(t, referenced[stopID],
				"stop %q named by trip %q's status must appear in references.stops", stopID, entry.TripId)
		}
	}
	require.True(t, sawStatusStop, "expected at least one status stop to assert against")
}

func TestTripsForRouteHandler_BoolParamParsing(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := tripsForRouteTestClock.UnixMilli()

	values := []struct {
		name       string
		query      string
		want       bool
		wantStatus int
	}{
		{name: "omitted defaults to true", query: "", want: true, wantStatus: http.StatusOK},
		{name: "explicit true", query: "=true", want: true, wantStatus: http.StatusOK},
		{name: "explicit false", query: "=false", want: false, wantStatus: http.StatusOK},
		{name: "empty value", query: "=", want: false, wantStatus: http.StatusOK},
		{name: "junk value", query: "=abc", want: false, wantStatus: http.StatusBadRequest},
	}

	assertFlag := func(t *testing.T, model *TripsForRouteResponse, flag string, want bool) {
		t.Helper()
		require.NotEmpty(t, model.Data.List, "fixture guarantees a trip at the pinned clock")
		switch flag {
		case "includeSchedule":
			for i, entry := range model.Data.List {
				if want {
					require.NotNil(t, entry.Schedule, "list[%d].schedule should be present", i)
				} else {
					assert.Nil(t, entry.Schedule, "list[%d].schedule should be omitted", i)
				}
			}
		case "includeStatus":
			for i, entry := range model.Data.List {
				if want {
					require.NotNil(t, entry.Status, "list[%d].status should be present", i)
					assert.NotEmpty(t, entry.Status.ActiveTripID, "list[%d].status.activeTripId should be set", i)
					assert.Contains(t, []string{"scheduled", "in_progress", "completed"}, entry.Status.Phase,
						"list[%d].status.phase should be a known value", i)
				} else {
					assert.Nil(t, entry.Status, "list[%d].status should be omitted", i)
				}
			}
		case "includeTrip":
			if want {
				assert.NotEmpty(t, model.Data.References.Trips, "references.trips should contain the fixture trip")
			} else {
				assert.Empty(t, model.Data.References.Trips, "references.trips should be empty")
			}
		case "includeReferences":
			if want {
				assert.NotEmpty(t, model.Data.References.Agencies, "references.agencies should be populated")
				assert.NotEmpty(t, model.Data.References.Routes, "references.routes should be populated")
				assert.NotEmpty(t, model.Data.References.Trips, "references.trips should be populated")
				assert.NotEmpty(t, model.Data.References.Stops, "references.stops should be populated")
			} else {
				assert.NotNil(t, model.Data.References.Agencies, "references.agencies should be non-nil")
				assert.Empty(t, model.Data.References.Agencies, "references.agencies should be empty")
				assert.NotNil(t, model.Data.References.Routes, "references.routes should be non-nil")
				assert.Empty(t, model.Data.References.Routes, "references.routes should be empty")
				assert.NotNil(t, model.Data.References.Trips, "references.trips should be non-nil")
				assert.Empty(t, model.Data.References.Trips, "references.trips should be empty")
				assert.NotNil(t, model.Data.References.Stops, "references.stops should be non-nil")
				assert.Empty(t, model.Data.References.Stops, "references.stops should be empty")
			}
		}
	}

	for _, flag := range []string{"includeSchedule", "includeStatus", "includeTrip", "includeReferences"} {
		for _, tt := range values {
			t.Run(flag+"/"+tt.name, func(t *testing.T) {
				url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", combinedRouteID, timeMs)
				if flag == "includeTrip" {
					// Isolate includeTrip by disabling schedule and status so auxiliary
					// references (e.g. activeTripId) do not populate references.trips.
					url += "&includeSchedule=false&includeStatus=false"
				}
				if tt.query != "" {
					url += "&" + flag + tt.query
				}

				resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

				require.Equal(t, tt.wantStatus, resp.StatusCode)
				if tt.wantStatus != http.StatusOK {
					return
				}
				assertFlag(t, &model, flag, tt.want)
			})
		}
	}

	t.Run("all omitted default to true", func(t *testing.T) {
		url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", combinedRouteID, timeMs)

		resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		for _, flag := range []string{"includeSchedule", "includeStatus", "includeTrip", "includeReferences"} {
			assertFlag(t, &model, flag, true)
		}
	})
}

func TestStripNumericSuffix(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"LLR_TRIP_1083.00060", "LLR_TRIP_1083"},
		{"LLR_TRIP_1083.0", "LLR_TRIP_1083"},
		{"LLR_TRIP_1083", "LLR_TRIP_1083"},         // no dot → unchanged
		{"LLR_TRIP_1083.abc", "LLR_TRIP_1083.abc"}, // non-digit suffix → unchanged
		{"LLR_TRIP_1083.", "LLR_TRIP_1083."},       // trailing dot only → unchanged
		{"12345", "12345"},                         // no dot → unchanged
		{"a.1.2", "a.1"},                           // strips last numeric segment only
	}
	for _, tt := range tests {
		assert.Equal(t, tt.expected, stripNumericSuffix(tt.input), "input: %q", tt.input)
	}
}

func TestTripsForRouteHandler_OutOfRangeNotEmitted(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name string
		url  string
	}{
		{
			name: "populated success path",
			url:  fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", combinedRouteID, tripsForRouteTestClock.UnixMilli()),
		},
		{
			name: "empty-list path",
			url:  fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", combinedRouteID, tripsForRouteTestClock.Add(12*time.Hour).UnixMilli()),
		},
		{
			name: "unknown-agency path",
			url:  fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", utils.FormCombinedID("UNKNOWN_AGENCY", "NONEXISTENT"), tripsForRouteTestClock.UnixMilli()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := fetchRawData(t, api, tt.url)

			_, ok := data["outOfRange"]
			assert.False(t, ok, "outOfRange key must NOT be present in trips-for-route response (spec-compliant)")
			_, ok = data["limitExceeded"]
			assert.True(t, ok, "limitExceeded key must still be present")
			_, ok = data["list"]
			assert.True(t, ok, "list key must be present")
			_, ok = data["references"]
			assert.True(t, ok, "references key must be present")
		})
	}
}

func TestCollectStopIDsFromSchedule_NilSchedule(t *testing.T) {
	stopIDsMap := map[string][]string{}

	collectStopIDsFromSchedule(nil, stopIDsMap)

	assert.Empty(t, stopIDsMap, "nil schedule must not add any entries")
}

func TestCollectStopIDsFromSchedule_PopulatesMap(t *testing.T) {
	schedule := &models.TripsSchedule{
		StopTimes: []models.StopTime{
			{StopID: "25_1001"},
			{StopID: "25_1002"},
			{StopID: "25_1003"},
		},
	}
	stopIDsMap := map[string][]string{}

	collectStopIDsFromSchedule(schedule, stopIDsMap)

	assert.Equal(t, map[string][]string{
		"1001": {"25_1001"},
		"1002": {"25_1002"},
		"1003": {"25_1003"},
	}, stopIDsMap)
}

func TestCollectStopIDsFromSchedule_SkipsMalformedIDs(t *testing.T) {
	schedule := &models.TripsSchedule{
		StopTimes: []models.StopTime{
			{StopID: "25_good"},
			{StopID: "no-underscore"},
		},
	}
	stopIDsMap := map[string][]string{}

	collectStopIDsFromSchedule(schedule, stopIDsMap)

	assert.Equal(t, map[string][]string{"good": {"25_good"}}, stopIDsMap,
		"malformed stop IDs must be silently skipped")
}

func TestCollectStopIDsFromSchedule_EmptyStopTimes(t *testing.T) {
	schedule := &models.TripsSchedule{StopTimes: []models.StopTime{}}
	stopIDsMap := map[string][]string{}

	collectStopIDsFromSchedule(schedule, stopIDsMap)

	assert.Empty(t, stopIDsMap)
}

// TestTripsForRouteHandler_InterlinedBlock verifies that when a block spans
// two routes (the queried route and another route), the entry's outer tripId
// resolves to the queried-route trip in the block while status.activeTripId
// reflects the vehicle's currently-running trip on the other route, and that
// schedule (built from tripId) carries the queried-route trip's own stop
// times rather than the active trip's.
func TestTripsForRouteHandler_InterlinedBlock(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-interline.zip", interlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := tripsForRouteTestClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-a")
	assert.Equal(t, expectedTripID, entry.TripId)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)

	// tfr-trip-a (the entry's own tripId) runs 11:20-11:50; the active trip
	// tfr-trip-b runs 11:55-12:05. Schedule must reflect tfr-trip-a's times.
	require.NotNil(t, entry.Schedule)
	require.Len(t, entry.Schedule.StopTimes, 2)
	assert.Equal(t, 11*time.Hour+20*time.Minute, entry.Schedule.StopTimes[0].ArrivalTime.Duration)
	assert.Equal(t, 11*time.Hour+50*time.Minute, entry.Schedule.StopTimes[1].ArrivalTime.Duration)
}

// A block is listed for a route only while one of its trips on that route, or
// the layover before one, is inside the 30 minute late and 10 minute early
// window, as in Java, even when its trip on another route is running.
func TestTripsForRouteHandler_InterlinedBlockNeedsRouteTripInWindow(t *testing.T) {
	tests := []struct {
		name       string
		start, end string
		otherEnd   string
		wantListed bool
	}{
		{"ended 30 minutes ago", "11:00:00", "11:30:00", "12:05:00", true},
		{"ended 31 minutes ago", "11:00:00", "11:29:00", "12:05:00", false},
		{"ended hours ago", "06:00:00", "06:30:00", "12:05:00", false},
		{"starts in 10 minutes", "12:10:00", "12:30:00", "12:05:00", true},
		{"starts in 11 minutes", "12:11:00", "12:30:00", "12:11:00", false},
		{"layover starts in 9 minutes", "17:00:00", "17:30:00", "12:09:00", true},
		{"layover starts in 11 minutes", "17:00:00", "17:30:00", "12:11:00", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := interlineFiles()
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"tfr-trip-a," + tt.start + "," + tt.start + "," + tripsForRouteStop1ID + ",1\n" +
				"tfr-trip-a," + tt.end + "," + tt.end + "," + tripsForRouteStop2ID + ",2\n" +
				"tfr-trip-b,11:55:00,11:55:00," + tripsForRouteStop1ID + ",1\n" +
				"tfr-trip-b," + tt.otherEnd + "," + tt.otherEnd + "," + tripsForRouteStop2ID + ",2\n"
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
				"trips-for-route-interline-window.zip", files)

			_, model := callAPIHandler[TripsForRouteResponse](t, api, fmt.Sprintf(
				"/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true",
				utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)))

			require.Equal(t, http.StatusOK, model.Code)
			if !tt.wantListed {
				assert.Empty(t, model.Data.List)
				return
			}
			require.Len(t, model.Data.List, 1)
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-a"), model.Data.List[0].TripId)
		})
	}
}

// TestTripsForRouteHandler_SharedIndexDoesNotLeakUnrelatedBlocks verifies
// that selecting an index through the requested route does not select other
// blocks merely because their trips share that index and overlap the window.
func TestTripsForRouteHandler_SharedIndexDoesNotLeakUnrelatedBlocks(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-shared-index.zip", sharedBlockTripIndexFiles())

	var indexCount int
	require.NoError(t, api.GtfsManager.GtfsDB.DB.QueryRow(`
		SELECT COUNT(DISTINCT block_trip_index_id)
		FROM block_trip_entry
		WHERE trip_id IN ('tfr-target-trip', 'tfr-unrelated-trip')`,
	).Scan(&indexCount))
	require.Equal(t, 1, indexCount, "fixture trips must share one block_trip_index")

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, tripsForRouteTestClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-target-trip"), model.Data.List[0].TripId)
}

// TestTripsForRouteHandler_InterlinedBlock_TripReference verifies that with
// includeTrip=true, the references include the queried-route trip selected as
// the entry's tripId (tfr-trip-a), carrying the queried route — not just the
// active trip on the other route.
func TestTripsForRouteHandler_InterlinedBlock_TripReference(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-interline.zip", interlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := tripsForRouteTestClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeTrip=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-a")
	expectedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	var refTrip *models.Trip
	for i := range model.Data.References.Trips {
		if model.Data.References.Trips[i].ID == expectedTripID {
			refTrip = &model.Data.References.Trips[i]
			break
		}
	}
	require.NotNil(t, refTrip, "references must include the queried-route trip tfr-trip-a")
	assert.Equal(t, expectedRouteID, refTrip.RouteID,
		"the reference must carry the queried route, not the active trip's route")
}

// TestTripsForRouteHandler_OvernightInterlinedBlock verifies that a block
// whose trips straddle midnight is resolved against the previous service day:
// at 00:30 the active trip is yesterday's tfr-yest-b (23:55–24:45), so the
// entry's tripId must resolve to yesterday's queried-route trip tfr-yest-a,
// not today's trip sharing the same block ID.
func TestTripsForRouteHandler_OvernightInterlinedBlock(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-overnight.zip", overnightInterlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-a")
	assert.Equal(t, expectedTripID, entry.TripId)
	// Yesterday's trips belong to the previous service day, so the service
	// date must be 2025-06-12, not today's.
	expectedServiceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, expectedServiceDate, entry.ServiceDate)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
	assert.Equal(t, expectedServiceDate, entry.Status.ServiceDate.UnixMilli())

	// The schedule must be resolved on the trip's service day (yesterday)
	// so that adjacent trips (like tfr-yest-b) are found.
	require.NotNil(t, entry.Schedule)
	assert.Equal(t, expectedActiveTripID, entry.Schedule.NextTripId)
}

// TestTripsForRouteHandler_LoopingRouteBlock verifies that when a block visits
// the queried route, leaves, and returns (route A → B → A), the entry's
// tripId resolves to the queried-route trip nearest to the active trip
// (tfr-loop-c), not the first match (tfr-loop-a).
func TestTripsForRouteHandler_LoopingRouteBlock(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(loopRouteClock),
		"trips-for-route-loop.zip", loopingRouteFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := loopRouteClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-loop-c")
	assert.Equal(t, expectedTripID, entry.TripId)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-loop-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
}

// TestTripsForRouteHandler_GapCase verifies the nearest-midpoint resolution
// across a layover gap: with the active trip tfr-gap-b running 10:00–10:30,
// the queried-route trips tfr-gap-a (09:30–09:50) and tfr-gap-c (10:35–10:50)
// both fall outside the active window, and the entry must resolve to
// tfr-gap-c, whose midpoint is closest to the active trip's midpoint.
func TestTripsForRouteHandler_GapCase(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(loopRouteClock),
		"trips-for-route-gap.zip", gapFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := loopRouteClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-gap-c")
	assert.Equal(t, expectedTripID, entry.TripId)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-gap-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
}

// TestTripsForRouteHandler_ReturnsBlocksDuringLayover verifies that a block
// does not disappear merely because the query time falls between its trips.
// The different-terminal case is important: its next trip starts at another
// stop, and it still has a block_layover index row.
func TestTripsForRouteHandler_ReturnsBlocksDuringLayover(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(layoverClock),
		"trips-for-route-layover.zip", layoverFiles())
	var sameTerminalLayovers, differentTerminalLayovers int
	require.NoError(t, api.GtfsManager.GtfsDB.DB.QueryRow(
		"SELECT COUNT(*) FROM block_layover WHERE block_id = ?", "tfr-same-block").Scan(&sameTerminalLayovers))
	require.NoError(t, api.GtfsManager.GtfsDB.DB.QueryRow(
		"SELECT COUNT(*) FROM block_layover WHERE block_id = ?", "tfr-diff-block").Scan(&differentTerminalLayovers))
	require.Equal(t, 1, sameTerminalLayovers)
	require.Equal(t, 1, differentTerminalLayovers)

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, layoverClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 2)

	activeTripIDs := make(map[string]string, len(model.Data.List))
	for _, entry := range model.Data.List {
		require.NotNil(t, entry.Status)
		activeTripIDs[entry.TripId] = entry.Status.ActiveTripID
	}

	// The two blocks intentionally exercise both outcomes of Java's
	// distance-based previous-versus-next trip selection.
	expectedSame := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-same-prev")
	expectedDifferent := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-diff-next")
	assert.Equal(t, expectedSame, activeTripIDs[expectedSame])
	assert.Equal(t, expectedDifferent, activeTripIDs[expectedDifferent])
}

// TestTripsForRouteHandler_InterlinedBlockAcrossServiceIDs verifies that a
// block still resolves when its active trip and its queried-route trip run
// under two different service_ids both active on the query date. Resolution
// must not require the block's trips to share one literal service_id.
func TestTripsForRouteHandler_InterlinedBlockAcrossServiceIDs(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-interline-multisvc.zip", twoServiceIDsInterlineFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := tripsForRouteTestClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-a")
	assert.Equal(t, expectedTripID, entry.TripId)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
}

// TestTripsForRouteHandler_ReusedBlockIDAcrossDays verifies that a block ID
// reused across two unrelated service_ids on consecutive calendar days
// resolves to the queried-route trip under the active trip's own service_id
// (tfr-yest-a), not a same-block candidate from the other day that merely
// happens to have a numerically closer time-of-day midpoint (tfr-today-a).
func TestTripsForRouteHandler_ReusedBlockIDAcrossDays(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-crossday.zip", crossDayBlockReuseFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-a")
	assert.Equal(t, expectedTripID, entry.TripId)
	require.NotNil(t, entry.Status)
	expectedActiveTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-b")
	assert.Equal(t, expectedActiveTripID, entry.Status.ActiveTripID)
}

// TestTripsForRouteHandler_ReusedBlockIDWithoutPreviousRouteEvidence verifies
// that a today-only queried-route block cannot pull in an unrelated active
// trip from yesterday merely because both services reuse the same block ID.
func TestTripsForRouteHandler_ReusedBlockIDWithoutPreviousRouteEvidence(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-asymmetric-crossday.zip", asymmetricCrossDayBlockReuseFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-today-only"), entry.TripId)
	assert.Equal(t, time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.ServiceDate)
	require.NotNil(t, entry.Status)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-today-only"), entry.Status.ActiveTripID)
}

// TestResolveInterlinedEntryTripID_FetchedTripMissingTimes verifies that a
// fetchedTrip with a NULL cached time window (possible for a trip with no
// stop_times rows) can't be used to compute a nearest-midpoint match, so
// resolution reports ok=false rather than silently treating it as midnight.
func TestResolveInterlinedEntryTripID_FetchedTripMissingTimes(t *testing.T) {
	fetchedTrip := gtfsdb.Trip{
		ID:        "tfr-no-times",
		RouteID:   "tfr-route-otr",
		ServiceID: "tfr-svc",
		BlockID:   nulls.String("tfr-block"),
		// MinArrivalTime/MaxDepartureTime left at their zero value: Valid=false.
	}
	entries := map[string][]blockTripEntry{
		"tfr-block": {{ID: "tfr-candidate", MinArrivalTime: 0, MaxDepartureTime: 100}},
	}

	_, resolved := resolveInterlinedEntryTripID(fetchedTrip, tripsForRouteRouteID, tripsForRouteAgencyID,
		entries, map[string]string{})

	assert.False(t, resolved)
}

// TestResolveInterlinedEntryTripID_NoCandidateInBlock verifies that
// resolveInterlinedEntryTripID reports ok=false when the active trip's block
// has no entries at all (no queried-route trip was found anywhere in it).
// The handler falls back to the active trip's own ID in this case — matching
// legacy OBA and preserving one entry per active block — rather than
// dropping the entry, since the block's own discovery queries scope strictly
// to the queried route, making this branch defensive rather than reachable
// through normal per-route block discovery.
func TestResolveInterlinedEntryTripID_NoCandidateInBlock(t *testing.T) {
	fetchedTrip := gtfsdb.Trip{
		ID:               "tfr-orphan-b",
		RouteID:          "tfr-route-otr",
		ServiceID:        "tfr-svc",
		BlockID:          nulls.String("tfr-orphan-block"),
		MinArrivalTime:   sql.NullInt64{Int64: int64(11*time.Hour + 55*time.Minute), Valid: true},
		MaxDepartureTime: sql.NullInt64{Int64: int64(12*time.Hour + 5*time.Minute), Valid: true},
	}

	_, resolved := resolveInterlinedEntryTripID(fetchedTrip, tripsForRouteRouteID, tripsForRouteAgencyID,
		map[string][]blockTripEntry{}, map[string]string{})

	assert.False(t, resolved)
}

// PastMidnightServiceDate verifies that a trip running past midnight (via the
// previous service day) reports yesterday's midnight as its serviceDate.
func TestTripsForRouteHandler_PastMidnightServiceDate(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-overnight.zip", overnightFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-a")
	assert.Equal(t, expectedTripID, entry.TripId)

	// The trip runs past midnight, so its service day is Thursday 2025-06-12.
	expectedServiceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, expectedServiceDate, entry.ServiceDate)

	// Status must agree with the entry's serviceDate.
	require.NotNil(t, entry.Status, "entry.Status should not be nil")
	assert.Equal(t, expectedServiceDate, entry.Status.ServiceDate.UnixMilli())
}

// TestTripsForRouteHandler_SituationReferences verifies that every situationId
// emitted on a list entry resolves to an entry in references.situations.
func TestTripsForRouteHandler_SituationReferences(t *testing.T) {
	// A dedicated manager, so the seeded alert is not clobbered by other tests
	// sharing the package-level fixture.
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	// Real-time alerts carry the raw (un-prefixed) route ID from the feed.
	rawRouteID := "151"
	api.GtfsManager.AddAlertForTest(gogtfs.Alert{
		ID:               "test-alert-trips-for-route",
		InformedEntities: []gogtfs.AlertInformedEntity{{RouteID: &rawRouteID}},
		Header:           []gogtfs.AlertText{{Text: "Test Route Alert", Language: "en"}},
	})

	// ParseTimeParameter ignores api.Clock when no time= is given, so pin the
	// handler's window explicitly. Midday Pacific on a weekday inside the RABA
	// fixture's calendar range, when its trips are running.
	queryTime := time.Date(2025, 6, 12, 19, 0, 0, 0, time.UTC)
	url := fmt.Sprintf("/api/where/trips-for-route/25_151.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		queryTime.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so situation references can be asserted")

	referenced := make(map[string]bool, len(model.Data.References.Situations))
	for _, situation := range model.Data.References.Situations {
		referenced[situation.ID] = true
	}

	var emitted []string
	for _, entry := range model.Data.List {
		for _, id := range entry.SituationIds {
			emitted = append(emitted, id)
			assert.True(t, referenced[id], "situationId %q must resolve to a situation reference", id)
		}
	}
	// The alert names a route but no agency, so its ID is scoped to the agency
	// the handler resolved the route under.
	require.Contains(t, emitted, "25_test-alert-trips-for-route",
		"expected the seeded alert to surface as a situationId")

	// The resolved date is handed to BuildTripStatus as well as stamped on the
	// entry, so the two must never disagree.
	for _, entry := range model.Data.List {
		if entry.Status == nil {
			continue
		}
		assert.Equal(t, entry.ServiceDate, entry.Status.ServiceDate.UnixMilli(),
			"entry %q reports a different serviceDate than its status", entry.TripId)
	}
}

// TestResolveDuplicatedBaseTrip covers the IDs a DUPLICATED real-time trip can
// arrive under, including the one that used to hand a nonexistent trip ID to
// the schedule and status builders.
func TestResolveDuplicatedBaseTrip(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()

	trips, err := api.GtfsManager.GtfsDB.Queries.ListTrips(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, trips, "fixture must contain trips")
	staticTripID := trips[0].ID

	tests := []struct {
		name        string
		dupTripID   string
		wantTripID  string
		wantMatched bool
	}{
		{
			name:        "Feed reuses the static trip ID",
			dupTripID:   staticTripID,
			wantTripID:  staticTripID,
			wantMatched: true,
		},
		{
			name:        "Feed appends a numeric suffix to the static trip ID",
			dupTripID:   staticTripID + ".00060",
			wantTripID:  staticTripID,
			wantMatched: true,
		},
		{
			name:        "Neither the suffixed nor the stripped ID resolves",
			dupTripID:   "no-such-trip.00060",
			wantTripID:  "no-such-trip.00060",
			wantMatched: false,
		},
		{
			name:        "Synthetic ID with nothing to strip",
			dupTripID:   "no-such-trip",
			wantTripID:  "no-such-trip",
			wantMatched: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseTripID, baseTrip, _ := api.resolveDuplicatedBaseTrip(ctx, tt.dupTripID)

			assert.Equal(t, tt.wantTripID, baseTripID)
			if tt.wantMatched {
				assert.Equal(t, tt.wantTripID, baseTrip.ID, "the returned trip must be the one the ID names")
			} else {
				assert.Empty(t, baseTrip.ID, "an unresolved trip must come back zeroed")
			}
		})
	}
}

// BlockSequence_AdjacentTripReferences verifies that schedule.previousTripId
// and schedule.nextTripId trips — which are not part of the handler's fetched
// trips — are fully populated in references.trips, not emitted as empty objects.
func TestTripsForRouteHandler_BlockSequence_AdjacentTripReferences(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trips-for-route-block-seq.zip", blockSequenceFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := blockSequenceClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeTrip=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2"), entry.TripId)
	require.NotNil(t, entry.Schedule)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1"), entry.Schedule.PreviousTripId)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-3"), entry.Schedule.NextTripId)

	refTrips := make(map[string]models.Trip)
	for _, ref := range model.Data.References.Trips {
		refTrips[ref.ID] = ref
	}

	// The adjacent block trips are not part of the handler's fetched trips, but
	// their full records must still be present in the references.
	expectedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	expectedBlockID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-seq-block")
	expectedServiceID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-svc")
	for i, tripID := range []string{"tfr-trip-1", "tfr-trip-3"} {
		ref, ok := refTrips[utils.FormCombinedID(tripsForRouteAgencyID, tripID)]
		require.Truef(t, ok, "references must include adjacent trip %s", tripID)
		assert.Equalf(t, expectedRouteID, ref.RouteID, "adjacent trip %s must carry a routeId", tripID)
		assert.NotEmptyf(t, ref.TripHeadsign, "adjacent trip %s must carry a headsign", tripID)
		assert.Equalf(t, expectedBlockID, ref.BlockID, "adjacent trip %s must carry its blockId", tripID)
		assert.Equalf(t, expectedServiceID, ref.ServiceID, "adjacent trip %s must carry its serviceId", tripID)
		assert.Truef(t,
			i == 0 ||
				ref.TripHeadsign != refTrips[utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1")].TripHeadsign,
			"adjacent trips must not both be the same record")
	}
}

func TestTripsForRouteHandler_BlockSequence_IncludeTripFalseKeepsScheduleTrips(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trips-for-route-block-seq.zip", blockSequenceFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := blockSequenceClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeTrip=false&includeStatus=false&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	// With includeTrip=false&includeStatus=false, references.trips should contain
	// exactly previousTripId and nextTripId (tfr-trip-1 and tfr-trip-3), without tfr-trip-2.
	expectedTripIDs := []string{
		utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1"),
		utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-3"),
	}
	refTripIDs := make([]string, 0, len(model.Data.References.Trips))
	for _, ref := range model.Data.References.Trips {
		refTripIDs = append(refTripIDs, ref.ID)
	}
	assert.ElementsMatch(t, expectedTripIDs, refTripIDs)
}

// TestTripsForRouteHandler_RouteReferencesFollowTripReferences verifies that,
// as in Java, a route and its agency reach references only through a trip
// reference or a stop: with status and schedule off, includeTrip=false leaves
// references.routes and references.agencies empty.
func TestTripsForRouteHandler_RouteReferencesFollowTripReferences(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trips-for-route-block-seq.zip", blockSequenceFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	tests := []struct {
		name         string
		includeTrip  bool
		wantTripIDs  []string
		wantRouteIDs []string
		wantAgencies []string
	}{
		{
			name:         "includeTrip=false",
			includeTrip:  false,
			wantTripIDs:  []string{},
			wantRouteIDs: []string{},
			wantAgencies: []string{},
		},
		{
			name:         "includeTrip=true",
			includeTrip:  true,
			wantTripIDs:  []string{utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2")},
			wantRouteIDs: []string{combinedRouteID},
			wantAgencies: []string{tripsForRouteAgencyID},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeTrip=%t&includeStatus=false&includeSchedule=false&time=%d",
				combinedRouteID, tt.includeTrip, blockSequenceClock.UnixMilli())

			resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, model.Data.List, 1)

			references := model.Data.References
			tripIDs := make([]string, 0, len(references.Trips))
			for _, trip := range references.Trips {
				tripIDs = append(tripIDs, trip.ID)
			}
			routeIDs := make([]string, 0, len(references.Routes))
			for _, route := range references.Routes {
				routeIDs = append(routeIDs, route.ID)
			}
			agencyIDs := make([]string, 0, len(references.Agencies))
			for _, agency := range references.Agencies {
				agencyIDs = append(agencyIDs, agency.ID)
			}
			assert.ElementsMatch(t, tt.wantTripIDs, tripIDs)
			assert.ElementsMatch(t, tt.wantRouteIDs, routeIDs)
			assert.ElementsMatch(t, tt.wantAgencies, agencyIDs)
		})
	}
}

// NullBlockServiceDayGuard verifies a trip found in both the current-day and
// previous-day null-block results keeps the current-day service date.
func TestTripsForRouteHandler_NullBlockServiceDayGuard(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-null-guard.zip", nullBlockDailyCrossMidnightFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1, "only the null-block trip should be returned")

	entry := model.Data.List[0]
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-dup-base")
	assert.Equal(t, expectedTripID, entry.TripId)

	// Both discovery windows match; the guard keeps the current-day match.
	expectedServiceDate := time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, expectedServiceDate, entry.ServiceDate)

	require.NotNil(t, entry.Status, "entry.Status should not be nil")
	assert.Equal(t, expectedServiceDate, entry.Status.ServiceDate.UnixMilli())
}

// DuplicatedTripPastMidnight verifies a DUPLICATED trip whose base trip's
// window crosses midnight reports yesterday's midnight as its serviceDate.
func TestTripsForRouteHandler_DuplicatedTripPastMidnight(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-dup-midnight.zip", nullBlockDailyCrossMidnightFiles())
	vehicleTimestamp := afterMidnightClock
	api.GtfsManager.MockAddDuplicatedVehicle("tfr-dup-veh", "tfr-dup-base.00060", tripsForRouteRouteID,
		internalgtfs.MockVehicleOptions{Timestamp: &vehicleTimestamp})

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 2, "expected the scheduled entry plus the DUPLICATED entry")

	prevDayMidnight := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	todayMidnight := time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli()

	var scheduledEntry, duplicatedEntry *models.TripsForRouteListEntry
	for i := range model.Data.List {
		switch model.Data.List[i].TripId {
		case utils.FormCombinedID(tripsForRouteAgencyID, "tfr-dup-base"):
			scheduledEntry = &model.Data.List[i]
		case utils.FormCombinedID(tripsForRouteAgencyID, "tfr-dup-base.00060"):
			duplicatedEntry = &model.Data.List[i]
		}
	}
	require.NotNil(t, scheduledEntry, "scheduled base-trip entry should be present")
	require.NotNil(t, duplicatedEntry, "DUPLICATED entry should be present")

	// Scheduled keeps today's date; the DUPLICATED run reports yesterday's.
	assert.Equal(t, todayMidnight, scheduledEntry.ServiceDate)
	assert.Equal(t, prevDayMidnight, duplicatedEntry.ServiceDate)

	// Status agrees with the DUPLICATED entry's serviceDate.
	require.NotNil(t, duplicatedEntry.Status, "DUPLICATED entry.Status should not be nil")
	assert.Equal(t, prevDayMidnight, duplicatedEntry.Status.ServiceDate.UnixMilli())
}

// PastMidnightServiceDate_BlockTrip is the block-path variant: the block is
// linked via the previous service day's window.
func TestTripsForRouteHandler_PastMidnightServiceDate_BlockTrip(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-overnight-block.zip", overnightBlockFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	timeMs := afterMidnightClock.UnixMilli()
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, timeMs)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	// The block is linked via tfr-yest-a (overlaps the previous day's window);
	// the active trip at 00:30 is tfr-yest-b.
	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-yest-b")
	assert.Equal(t, expectedTripID, entry.TripId)

	expectedServiceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, expectedServiceDate, entry.ServiceDate)

	// Status must agree with the entry's serviceDate.
	require.NotNil(t, entry.Status, "entry.Status should not be nil")
	assert.Equal(t, expectedServiceDate, entry.Status.ServiceDate.UnixMilli())
}

// TestTripsForRouteHandler_ReusedActiveBlockIDAcrossServiceDays verifies that
// resolving today's occurrence of a block does not suppress a distinct,
// simultaneously active occurrence from the previous service day.
func TestTripsForRouteHandler_ReusedActiveBlockIDAcrossServiceDays(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-active-reused-block.zip", activeReusedBlockFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 2)

	serviceDates := make(map[string]int64, len(model.Data.List))
	for _, entry := range model.Data.List {
		serviceDates[entry.TripId] = entry.ServiceDate
	}
	todayTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-active-today")
	yesterdayTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-active-yest")
	assert.Equal(t, time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli(), serviceDates[todayTripID])
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli(), serviceDates[yesterdayTripID])
}

// TestBuildTripReferences_FetchesUnprefetchedTrips verifies that trips
// referenced by entry TripId or Status.ActiveTripID are fetched and fully
// populated in references.trips when not pre-fetched.
func TestBuildTripReferences_FetchesUnprefetchedTrips(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trips-for-route-block-seq.zip", blockSequenceFiles())
	ctx := context.Background()

	// Only tfr-trip-2 is pre-fetched; tfr-trip-1 (referenced by an entry
	// TripId) and tfr-trip-3 (referenced by Status.ActiveTripID) are not.
	preFetchedTrip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, "tfr-trip-2")
	require.NoError(t, err)

	entries := []models.TripsForRouteListEntry{
		{TripId: utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1")},
		{
			TripId: utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2"),
			Status: &models.TripStatus{ActiveTripID: utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-3")},
		},
	}

	references, err := api.buildTripReferences(ctx, tripReferenceParams{
		IncludeTrip:     true,
		Trips:           entries,
		PreFetchedTrips: []gtfsdb.Trip{preFetchedTrip},
	})
	require.NoError(t, err)

	refTrips := make(map[string]models.Trip)
	for _, ref := range references.Trips {
		refTrips[ref.ID] = ref
	}

	expectedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	expectedBlockID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-seq-block")
	expectedServiceID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-svc")

	for _, tc := range []struct {
		name   string
		tripID string
	}{
		{name: "entry TripId", tripID: "tfr-trip-1"},
		{name: "status ActiveTripID", tripID: "tfr-trip-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, ok := refTrips[utils.FormCombinedID(tripsForRouteAgencyID, tc.tripID)]
			require.Truef(t, ok, "references must include the trip referenced by %s", tc.name)
			assert.Equal(t, expectedRouteID, ref.RouteID)
			assert.NotEmpty(t, ref.TripHeadsign)
			assert.Equal(t, expectedBlockID, ref.BlockID)
			assert.Equal(t, expectedServiceID, ref.ServiceID)
		})
	}
}

// tripFetchFailureDB wraps the GTFS DB and fails GetTripsByIDs lookups that
// query any trip ID in failWhenArgsContain. The handler's active-trip fetch
// never queries those IDs, so only the buildTripReferences lookup fails.
type tripFetchFailureDB struct {
	gtfsdb.DBTX
	failWith            error
	failWhenArgsContain []string
}

func (f *tripFetchFailureDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: GetTripsByIDs") {
		for _, arg := range args {
			tripID, ok := arg.(string)
			if !ok {
				continue
			}
			for _, failID := range f.failWhenArgsContain {
				if tripID == failID {
					return nil, f.failWith
				}
			}
		}
	}
	return f.DBTX.QueryContext(ctx, query, args...)
}

// TestTripsForRouteHandler_ReferenceLookupFailureDegradesGracefully verifies
// that a failure to fetch a referenced trip degrades gracefully: the handler
// logs and continues, still returning a 200 with the other references intact,
// rather than failing the whole response.
func TestTripsForRouteHandler_ReferenceLookupFailureDegradesGracefully(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trips-for-route-block-seq.zip", blockSequenceFiles())

	// Block-adjacent trips are referenced by tfr-trip-2's schedule but are
	// not part of the handler's fetched trips.
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(&tripFetchFailureDB{
		DBTX:                api.GtfsManager.GtfsDB.DB,
		failWith:            errors.New("forced lookup failure"),
		failWhenArgsContain: []string{"tfr-trip-1", "tfr-trip-3"},
	})

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeTrip=true&time=%d",
		combinedRouteID, blockSequenceClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 1)

	refTrips := make(map[string]models.Trip)
	for _, ref := range model.Data.References.Trips {
		refTrips[ref.ID] = ref
	}
	require.Contains(t, refTrips, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2"),
		"the pre-fetched entry trip must still be referenced despite the lookup failure")
	require.NotContains(t, refTrips, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1"),
		"the unfetchable adjacent trip must not appear in references")
}

// previousDayBlockFailureDB wraps the GTFS DB and fails the second
// GetBlockTripIndexIDsForRoute call. The handler looks up the query day's
// blocks first and the previous day's second, so only the previous-day
// lookup fails.
type previousDayBlockFailureDB struct {
	gtfsdb.DBTX
	failWith   error
	blockCalls int
}

func (f *previousDayBlockFailureDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: GetBlockTripIndexIDsForRoute") {
		f.blockCalls++
		if f.blockCalls == 2 {
			return nil, f.failWith
		}
	}
	return f.DBTX.QueryContext(ctx, query, args...)
}

// TestTripsForRouteHandler_PreviousDayBlockFailureKeepsQueryDayTrips verifies
// that a failed previous-day block lookup is logged and skipped, so the trips
// found on the query day still come back with a 200.
func TestTripsForRouteHandler_PreviousDayBlockFailureKeepsQueryDayTrips(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-previous-day-failure.zip", crossAgencyInterlineFiles())
	failingDB := &previousDayBlockFailureDB{
		DBTX:     api.GtfsManager.GtfsDB.DB,
		failWith: errors.New("forced previous-day lookup failure"),
	}
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(failingDB)

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, 2, failingDB.blockCalls, "the previous-day block lookup must run and fail")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-xa"), model.Data.List[0].TripId)
}

// TestTripsForRouteHandler_StopRoutesResolveInReferences verifies that every route referenced by a stop
// (including routes no returned trip runs on) resolve to a route on references.routes and that these
// route agencies resolve in references.agencies.
func TestTripsForRouteHandler_StopRoutesResolveInReferences(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-orphan-stop-route.zip", orphanStopRouteFiles())

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&time=%d",
		combinedRouteID, tripsForRouteTestClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1, "only the queried route's trip should be active at the pinned clock")

	expectedTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)
	assert.Equal(t, expectedTripID, model.Data.List[0].TripId,
		"the single returned trip must be the queried route's, not the orphan route's")

	refs := model.Data.References

	referenceRouteIDs := make(map[string]bool, len(refs.Routes))
	for _, route := range refs.Routes {
		referenceRouteIDs[route.ID] = true
	}
	referenceAgencyIDs := make(map[string]bool, len(refs.Agencies))
	for _, agency := range refs.Agencies {
		referenceAgencyIDs[agency.ID] = true
	}

	combinedOrphanRouteID := utils.FormCombinedID(orphanRouteAgencyID, orphanRouteID)
	require.Len(t, refs.Stops, 2, "references.stops should reference both fixture stops when includeSchedule=true")
	for _, stop := range refs.Stops {
		assert.Contains(t, stop.RouteIDs, combinedOrphanRouteID,
			"stop %s should name the orphan route from the other agency", stop.ID)
	}

	for _, stop := range refs.Stops {
		for _, routeID := range stop.RouteIDs {
			assert.True(t, referenceRouteIDs[routeID],
				"stop %s emits routeId %s, which must resolve in references.routes", stop.ID, routeID)
		}
		for _, routeID := range stop.StaticRouteIDs {
			assert.True(t, referenceRouteIDs[routeID],
				"stop %s emits staticRouteId %s, which must resolve in references.routes", stop.ID, routeID)
		}
	}

	assert.Contains(t, referenceAgencyIDs, orphanRouteAgencyID,
		"references.agencies should contain agency: %s for orphaned route: %s", orphanRouteAgencyID, orphanRouteID)
	for _, route := range refs.Routes {
		assert.True(t, referenceAgencyIDs[route.AgencyID],
			"references.routes entry %s has agencyId %s, which must resolve in references.agencies", route.ID, route.AgencyID)
	}
}

// duplicatedTripLookupFailDB wraps DBTX and forces a database error on GetTrip queries
// where the requested trip ID matches specific test values.
type duplicatedTripLookupFailDB struct {
	gtfsdb.DBTX
}

func (f *duplicatedTripLookupFailDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "GetTrip") && len(args) > 0 {
		tripID, ok := args[0].(string)
		if ok {
			if tripID == "fail-direct" || tripID == "fail-stripped" {
				return f.DBTX.QueryRowContext(ctx, "SELECT syntax error")
			}
		}
	}
	return f.DBTX.QueryRowContext(ctx, query, args...)
}

func TestTripsForRouteHandler_OmitsUnresolvedDuplicatedTrip(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
	api.GtfsManager.MockResetRealTimeData()

	api.GtfsManager.MockAddDuplicatedVehicleDirect(tripsForRouteRouteID, gogtfs.Vehicle{
		ID: &gogtfs.VehicleID{ID: "vehicle-unresolved"},
		Trip: &gogtfs.Trip{
			ID: gogtfs.TripID{
				ID:                   "no-such-trip.00060",
				RouteID:              tripsForRouteRouteID,
				ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
			},
		},
	})

	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=true&time=%d",
		combinedRouteID, tripsForRouteTestClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	dupTripID := utils.FormCombinedID(tripsForRouteAgencyID, "no-such-trip.00060")
	require.NotEmpty(t, model.Data.List, "the scheduled trip still appears")
	for _, entry := range model.Data.List {
		assert.NotEqual(t, dupTripID, entry.TripId)
	}
}

func TestTripsForRouteHandler_DuplicatedTripLookupFailures(t *testing.T) {
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)

	t.Run("direct lookup database error", func(t *testing.T) {
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
		api.GtfsManager.MockResetRealTimeData()

		api.GtfsManager.MockAddDuplicatedVehicleDirect(tripsForRouteRouteID, gogtfs.Vehicle{
			ID: &gogtfs.VehicleID{ID: "vehicle-fail-direct"},
			Trip: &gogtfs.Trip{
				ID: gogtfs.TripID{
					ID:                   "fail-direct",
					RouteID:              tripsForRouteRouteID,
					ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
				},
			},
		})

		originalQueries := api.GtfsManager.GtfsDB.Queries
		api.GtfsManager.GtfsDB.Queries = gtfsdb.New(&duplicatedTripLookupFailDB{
			DBTX: api.GtfsManager.GtfsDB.DB,
		})
		t.Cleanup(func() {
			api.GtfsManager.GtfsDB.Queries = originalQueries
		})

		url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d&includeSchedule=false", combinedRouteID, tripsForRouteTestClock.UnixMilli())
		resp, _ := callAPIHandler[TripsForRouteResponse](t, api, url)

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("fallback lookup database error", func(t *testing.T) {
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
		api.GtfsManager.MockResetRealTimeData()

		api.GtfsManager.MockAddDuplicatedVehicleDirect(tripsForRouteRouteID, gogtfs.Vehicle{
			ID: &gogtfs.VehicleID{ID: "vehicle-fail-stripped"},
			Trip: &gogtfs.Trip{
				ID: gogtfs.TripID{
					ID:                   "fail-stripped.00060",
					RouteID:              tripsForRouteRouteID,
					ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
				},
			},
		})

		originalQueries := api.GtfsManager.GtfsDB.Queries
		api.GtfsManager.GtfsDB.Queries = gtfsdb.New(&duplicatedTripLookupFailDB{
			DBTX: api.GtfsManager.GtfsDB.DB,
		})
		t.Cleanup(func() {
			api.GtfsManager.GtfsDB.Queries = originalQueries
		})

		url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d&includeSchedule=false", combinedRouteID, tripsForRouteTestClock.UnixMilli())
		resp, _ := callAPIHandler[TripsForRouteResponse](t, api, url)

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("legitimate fallback success", func(t *testing.T) {
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "trips-for-route.zip", basicTripsForRouteFiles())
		api.GtfsManager.MockResetRealTimeData()

		api.GtfsManager.MockAddDuplicatedVehicleDirect(tripsForRouteRouteID, gogtfs.Vehicle{
			ID: &gogtfs.VehicleID{ID: "vehicle-fallback-success"},
			Trip: &gogtfs.Trip{
				ID: gogtfs.TripID{
					ID:                   "tfr-trip.00060",
					RouteID:              tripsForRouteRouteID,
					ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
				},
			},
		})

		url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d", combinedRouteID, tripsForRouteTestClock.UnixMilli())
		resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)

		found := false
		for _, entry := range model.Data.List {
			if entry.TripId == utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip.00060") {
				found = true
				break
			}
		}
		assert.True(t, found, "duplicated trip entry should be present in response list")
	})
}

// crossAgencyLayoverFiles puts the queried route's only trip out of reach at the
// request time and gives the other agency, a day behind in Los Angeles, two trips
// that bracket its own local time. The block is therefore between trips for agency
// B and not yet running for agency A.
func crossAgencyLayoverFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n" +
			tfrAgencyB + ",Other Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tfrAgencyB + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-a,0,0,0,0,1,0,0,20250613,20250613\n" +
			"tfr-svc-b,0,0,0,1,0,0,0,20250612,20250612\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n" +
			"tfr-stop3,Stop Three,37.7949,-122.3994\n" +
			"tfr-stop4,Stop Four,37.8049,-122.3894\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-a,tfr-xa,Headsign A,0,tfr-xblock\n" +
			"tfr-route-otr,tfr-svc-b,tfr-xb-prev,Headsign B1,0,tfr-xblock\n" +
			"tfr-route-otr,tfr-svc-b,tfr-xb-next,Headsign B2,0,tfr-xblock\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-xa,00:35:00,00:35:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-xa,00:50:00,00:50:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-xb-prev,17:00:00,17:00:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-xb-prev,17:20:00,17:20:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-xb-next,17:40:00,17:40:00,tfr-stop3,1\n" +
			"tfr-xb-next,18:00:00,18:00:00,tfr-stop4,2\n",
	}
}

// TestTripsForRouteHandler_CrossAgencyLayoverUsesTripAgencyClock verifies that a block
// between trips is resolved on the clock of the agency whose trips bracket the request
// time: the status carries that agency's service date, and the entry keeps the queried
// route agency's.
func TestTripsForRouteHandler_CrossAgencyLayoverUsesTripAgencyClock(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-cross-agency-layover.zip", crossAgencyLayoverFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)

	entry := model.Data.List[0]
	require.NotNil(t, entry.Status)
	assert.Contains(t, entry.Status.ActiveTripID, "tfr-xb")

	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, losAngeles).UnixMilli(), entry.Status.ServiceDate.UnixMilli(),
		"the active trip's service date must come from its own agency's clock")
	assert.Equal(t, time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.ServiceDate,
		"the entry keeps the queried route agency's service date")
}

// TestRouteZoneServiceDates_SkipsUnusableAgencyZone verifies that an agency with a
// time zone the runtime cannot load is left out rather than failing a request for a
// route that belongs to another agency.
func TestRouteZoneServiceDates_SkipsUnusableAgencyZone(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()

	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	agencies := []gtfsdb.Agency{
		{ID: "A1", Timezone: "America/Los_Angeles"},
		{ID: "BROKEN", Timezone: "Not/AZone"},
	}

	resolvers, locations, err := api.routeZoneServiceDates(ctx, agencies, "A1", losAngeles,
		time.Date(2025, 6, 13, 0, 30, 0, 0, time.UTC), "R1")

	require.NoError(t, err)
	require.Contains(t, resolvers, losAngeles.String())
	assert.Contains(t, locations, "A1")
	assert.NotContains(t, locations, "BROKEN", "an agency with an unusable zone must not join the candidate set")
}

// previousDayLayoverFiles has a block from yesterday's service in layover after midnight,
// with its next trip starting outside the running window.
func previousDayLayoverFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n" +
			"tfr-stop3,Stop Three,37.7949,-122.3994\n" +
			"tfr-stop4,Stop Four,37.8049,-122.3894\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-late-prev,Late Previous,0,tfr-late-block\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-late-next,Late Next,0,tfr-late-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-late-prev,23:40:00,23:40:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-late-prev,24:05:00,24:05:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-late-next,24:45:00,24:45:00,tfr-stop3,1\n" +
			"tfr-late-next,25:10:00,25:10:00,tfr-stop4,2\n",
	}
}

func TestTripsForRouteHandler_PreviousDayLayoverKeepsItsServiceDate(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-previous-day-layover.zip", previousDayLayoverFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	require.NotNil(t, entry.Status)
	assert.Contains(t, entry.Status.ActiveTripID, "tfr-late-next")

	yesterday := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, yesterday, entry.ServiceDate)
	assert.Equal(t, yesterday, entry.Status.ServiceDate.UnixMilli())
}

// crossZonePreviousDayFiles interlines a route trip from yesterday's UTC service with a
// Los Angeles trip whose local service day is the UTC route's previous day.
func crossZonePreviousDayFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n" +
			tfrAgencyB + ",Other Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tfrAgencyB + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-a,0,0,0,1,0,0,0,20250612,20250612\n" +
			"tfr-svc-b,0,0,0,1,0,0,0,20250612,20250612\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc-a,tfr-ya,Headsign A,0,tfr-zblock\n" +
			"tfr-route-otr,tfr-svc-b,tfr-lb,Headsign B,0,tfr-zblock\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-ya,23:40:00,23:40:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-ya,24:15:00,24:15:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-lb,17:20:00,17:20:00," + tripsForRouteStop2ID + ",1\n" +
			"tfr-lb,17:50:00,17:50:00," + tripsForRouteStop1ID + ",2\n",
	}
}

func TestTripsForRouteHandler_CrossZoneTripOnTheRoutesPreviousDay(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-cross-zone-previous-day.zip", crossZonePreviousDayFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	require.NotNil(t, entry.Status)
	assert.Contains(t, entry.Status.ActiveTripID, "tfr-lb")
	assert.Contains(t, entry.TripId, "tfr-ya")

	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, losAngeles).UnixMilli(), entry.Status.ServiceDate.UnixMilli())
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.ServiceDate)
}

// interlinedEntryAfterMidnightFiles has yesterday's block running past midnight, with
// another route's trip active now and the queried route's trip starting later.
func interlinedEntryAfterMidnightFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			tripsForRouteAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			tripsForRouteRouteID + "," + tripsForRouteAgencyID + ",TR,Test Route,3\n" +
			"tfr-route-otr," + tripsForRouteAgencyID + ",OR,Other Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfr-svc-yest,0,0,0,1,0,0,0,20250612,20250612\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			tripsForRouteStop1ID + ",Stop One,37.7749,-122.4194\n" +
			tripsForRouteStop2ID + ",Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			"tfr-route-otr,tfr-svc-yest,tfr-late-otr,Other,0,tfr-late-iblock\n" +
			tripsForRouteRouteID + ",tfr-svc-yest,tfr-late-route,Route,0,tfr-late-iblock\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfr-late-otr,24:10:00,24:10:00," + tripsForRouteStop1ID + ",1\n" +
			"tfr-late-otr,24:35:00,24:35:00," + tripsForRouteStop2ID + ",2\n" +
			"tfr-late-route,24:40:00,24:40:00," + tripsForRouteStop2ID + ",1\n" +
			"tfr-late-route,25:10:00,25:10:00," + tripsForRouteStop1ID + ",2\n",
	}
}

func TestTripsForRouteHandler_InterlinedEntryKeepsTheBlocksServiceDay(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-interlined-entry-after-midnight.zip", interlinedEntryAfterMidnightFiles())
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	require.NotNil(t, entry.Status)
	assert.Contains(t, entry.Status.ActiveTripID, "tfr-late-otr")
	assert.Contains(t, entry.TripId, "tfr-late-route")

	yesterday := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli()
	assert.Equal(t, yesterday, entry.Status.ServiceDate.UnixMilli())
	assert.Equal(t, yesterday, entry.ServiceDate)
}

func TestTripsForRouteHandler_CrossZoneEntryKeepsTheBlocksServiceDay(t *testing.T) {
	files := crossZonePreviousDayFiles()
	files["trips.txt"] += tripsForRouteRouteID + ",tfr-svc-a,tfr-ya-early,Headsign A,0,tfr-zblock\n"
	files["stop_times.txt"] += "tfr-ya-early,18:00:00,18:00:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-ya-early,18:30:00,18:30:00," + tripsForRouteStop2ID + ",2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(afterMidnightClock),
		"trips-for-route-cross-zone-entry.zip", files)
	combinedRouteID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteRouteID)
	url := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true&time=%d",
		combinedRouteID, afterMidnightClock.UnixMilli())

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	entry := model.Data.List[0]
	require.NotNil(t, entry.Status)
	assert.Contains(t, entry.Status.ActiveTripID, "tfr-lb")
	require.Contains(t, entry.TripId, "tfr-ya-early")
	assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli(), entry.ServiceDate)
}

type shapeFetchFailureDB struct {
	gtfsdb.DBTX
	failWith error
}

func (f *shapeFetchFailureDB) QueryContext(
	ctx context.Context,
	query string,
	args ...any,
) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: GetShapePointsByTripID :many") {
		return nil, f.failWith
	}

	return f.DBTX.QueryContext(ctx, query, args...)
}

func TestTripsForRouteHandler_ShapeLookupFailureDegradesGracefully(t *testing.T) {
	api := createTestApiWithGTFSFixture(
		t,
		clock.NewMockClock(tripsForRouteTestClock),
		"trips-for-route-shape-error.zip",
		shapedTripsForRouteFiles(),
	)

	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(&shapeFetchFailureDB{
		DBTX:     api.GtfsManager.GtfsDB.DB,
		failWith: errors.New("forced shape lookup failure"),
	})

	var logBuf bytes.Buffer
	previousLogger := slog.Default()

	slog.SetDefault(
		logging.NewStructuredLogger(&logBuf, slog.LevelWarn),
	)

	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
	})

	combinedRouteID := utils.FormCombinedID(
		tripsForRouteAgencyID,
		tripsForRouteRouteID,
	)

	url := fmt.Sprintf(
		"/api/where/trips-for-route/%s.json?key=TEST&includeSchedule=true&includeStatus=false&includeTrip=false&time=%d",
		combinedRouteID,
		tripsForRouteTestClock.UnixMilli(),
	)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)

	require.NotNil(t, model.Data.List[0].Schedule)
	require.Len(t, model.Data.List[0].Schedule.StopTimes, 2)

	stopTimes := model.Data.List[0].Schedule.StopTimes
	assert.Zero(t, stopTimes[0].DistanceAlongTrip)
	assert.Positive(t, stopTimes[1].DistanceAlongTrip, "distances fall back to stop to stop")

	assert.Contains(
		t,
		logBuf.String(),
		"failed to get shape points for schedule",
	)

	assert.Contains(
		t,
		logBuf.String(),
		"forced shape lookup failure",
	)
}

func shapedTripsForRouteFiles() map[string]string {
	files := basicTripsForRouteFiles()

	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,direction_id,block_id,shape_id\n" +
		tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "," + tripsForRouteHeadsign + ",0,tfr-block,tfr-shape\n"

	files["shapes.txt"] = "shape_id,shape_pt_sequence,shape_pt_lat,shape_pt_lon,shape_dist_traveled\n" +
		"tfr-shape,0,37.7749,-122.4194,0\n" +
		"tfr-shape,1,37.7849,-122.4094,1400\n"

	return files
}

func TestTripsForRouteHandler_ScheduleFrequencyMatchesActiveWindow(t *testing.T) {
	api := createTestApiWithNewWindowFrequencyData(t)
	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)

	url := fmt.Sprintf(
		"/api/where/trips-for-route/%s.json?key=TEST&time=%d&includeSchedule=true",
		combinedRouteID,
		frequencyNewWindowFixtureClock.UnixMilli(),
	)

	resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var matched *models.TripsForRouteListEntry
	for i := range model.Data.List {
		if model.Data.List[i].TripId == utils.FormCombinedID(freqAgencyID, freqTwoWindowTripID) {
			matched = &model.Data.List[i]
			break
		}
	}

	require.NotNil(t, matched, "expected frequency trip %q in response", freqTwoWindowTripID)
	require.NotNil(t, matched.Frequency, "expected entry frequency to be populated")
	require.NotNil(t, matched.Schedule, "expected trip schedule to be included")
	require.NotNil(t, matched.Schedule.Frequency, "expected schedule frequency to be populated")

	assert.Equal(t, matched.Frequency.Headway, matched.Schedule.Frequency.Headway)
	assert.Equal(t, 1200*time.Second, matched.Schedule.Frequency.Headway.Duration)
}
