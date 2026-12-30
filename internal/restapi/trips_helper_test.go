package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// TestDistanceToLineSegment tests the helper function that calculates distance from a point to a line segment
func TestDistanceToLineSegment(t *testing.T) {
	tests := []struct {
		name             string
		px, py           float64 // point coordinates
		x1, y1, x2, y2   float64 // line segment endpoints
		expectedRatioMin float64 // minimum expected ratio (for ranges)
		expectedRatioMax float64 // maximum expected ratio (for ranges)
		expectedRatio    float64 // expected ratio (for exact matches)
		description      string
	}{
		{
			name:          "Point projects onto middle of segment",
			px:            0.5,
			py:            1.0,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            0.0,
			expectedRatio: 0.5,
			description:   "Point above middle of horizontal segment should project to middle (t=0.5)",
		},
		{
			name:          "Point projects onto start of segment",
			px:            0.0,
			py:            1.0,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            0.0,
			expectedRatio: 0.0,
			description:   "Point above start should project to start (t=0.0)",
		},
		{
			name:          "Point projects onto end of segment",
			px:            1.0,
			py:            1.0,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            0.0,
			expectedRatio: 1.0,
			description:   "Point above end should project to end (t=1.0)",
		},
		{
			name:          "Point beyond start is clamped",
			px:            -1.0,
			py:            0.0,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            0.0,
			expectedRatio: 0.0,
			description:   "Point beyond start should clamp to start (t=0.0)",
		},
		{
			name:          "Point beyond end is clamped",
			px:            2.0,
			py:            0.0,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            0.0,
			expectedRatio: 1.0,
			description:   "Point beyond end should clamp to end (t=1.0)",
		},
		{
			name:          "Vertical segment",
			px:            1.0,
			py:            0.5,
			x1:            0.0,
			y1:            0.0,
			x2:            0.0,
			y2:            1.0,
			expectedRatio: 0.5,
			description:   "Point beside middle of vertical segment should project to middle",
		},
		{
			name:          "Diagonal segment",
			px:            0.5,
			py:            0.5,
			x1:            0.0,
			y1:            0.0,
			x2:            1.0,
			y2:            1.0,
			expectedRatio: 0.5,
			description:   "Point on diagonal line should project correctly",
		},
		{
			name:          "Zero-length segment (point)",
			px:            1.0,
			py:            1.0,
			x1:            0.0,
			y1:            0.0,
			x2:            0.0,
			y2:            0.0,
			expectedRatio: 0.0,
			description:   "Zero-length segment should return ratio 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			distance, ratio := distanceToLineSegment(tt.px, tt.py, tt.x1, tt.y1, tt.x2, tt.y2)

			// Verify ratio is correct
			assert.InDelta(t, tt.expectedRatio, ratio, 0.001, "Ratio should match expected value: %s", tt.description)

			// Verify ratio is within valid range [0, 1]
			assert.GreaterOrEqual(t, ratio, 0.0, "Ratio should be >= 0")
			assert.LessOrEqual(t, ratio, 1.0, "Ratio should be <= 1")

			// Verify distance is non-negative
			assert.GreaterOrEqual(t, distance, 0.0, "Distance should be non-negative")
		})
	}
}

// TestDistanceToLineSegment_GeographicCoordinates tests with realistic lat/lon coordinates
func TestDistanceToLineSegment_GeographicCoordinates(t *testing.T) {
	tests := []struct {
		name          string
		stopLat       float64
		stopLon       float64
		shapeLat1     float64
		shapeLon1     float64
		shapeLat2     float64
		shapeLon2     float64
		expectedRatio float64
		description   string
	}{
		{
			name:          "Stop near middle of route segment",
			stopLat:       40.5900,
			stopLon:       -122.3900,
			shapeLat1:     40.5890,
			shapeLon1:     -122.3890,
			shapeLat2:     40.5910,
			shapeLon2:     -122.3910,
			expectedRatio: 0.5,
			description:   "Stop near midpoint of diagonal segment",
		},
		{
			name:          "Stop near start of route segment",
			stopLat:       40.5891,
			stopLon:       -122.3891,
			shapeLat1:     40.5890,
			shapeLon1:     -122.3890,
			shapeLat2:     40.5910,
			shapeLon2:     -122.3910,
			expectedRatio: 0.1,
			description:   "Stop near start of segment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			distance, ratio := distanceToLineSegment(
				tt.stopLat, tt.stopLon,
				tt.shapeLat1, tt.shapeLon1,
				tt.shapeLat2, tt.shapeLon2,
			)

			// For geographic coordinates, we expect the ratio to be approximately correct
			// but not exact due to the Haversine approximation
			assert.InDelta(t, tt.expectedRatio, ratio, 0.15, "Ratio should be approximately correct: %s", tt.description)
			assert.GreaterOrEqual(t, distance, 0.0, "Distance should be non-negative")
		})
	}
}

// TestCalculateBatchStopDistances verifies the new Monotonic Search logic
func TestCalculateBatchStopDistances(t *testing.T) {

	api := createTestApi(t)
	defer api.Shutdown()

	// Setup a simple straight line shape (1 meter per point)
	// Point 0: (0,0), Point 1: (0, 0.00001), ...
	shapePoints := make([]gtfs.ShapePoint, 100)
	for i := range 100 {
		shapePoints[i] = gtfs.ShapePoint{
			Latitude:  0.0,
			Longitude: float64(i) * 0.00001, // Roughly 1.1 meters per index
		}
	}

	// 2. Setup Stops at known indices
	stopCoords := map[string]struct{ lat, lon float64 }{
		"stop_A": {lat: 0.0, lon: shapePoints[10].Longitude},
		"stop_B": {lat: 0.0, lon: shapePoints[50].Longitude},
		"stop_C": {lat: 0.0, lon: shapePoints[90].Longitude},
	}

	stops := []gtfsdb.StopTime{
		{StopID: "stop_A", ArrivalTime: 100},
		{StopID: "stop_B", ArrivalTime: 200},
		{StopID: "stop_C", ArrivalTime: 300},
	}

	results := api.calculateBatchStopDistances(stops, shapePoints, stopCoords, "agency_1")

	assert.Equal(t, 3, len(results), "Should return 3 results")

	// Distance A should be roughly the distance to index 10
	// Distance B should be roughly the distance to index 50
	// Distance C should be roughly the distance to index 90
	assert.Greater(t, results[1].DistanceAlongTrip, results[0].DistanceAlongTrip, "Stop B should be further than Stop A")
	assert.Greater(t, results[2].DistanceAlongTrip, results[1].DistanceAlongTrip, "Stop C should be further than Stop B")

	assert.NotZero(t, results[0].DistanceAlongTrip, "Distance should not be zero")
}

// A trip without a usable shape is measured stop to stop, as Java does, so a
// stop visited twice still gets a larger distance the second time.
func TestCalculateBatchStopDistances_WithoutUsableShape(t *testing.T) {
	api := &RestAPI{}
	stopCoords := map[string]struct{ lat, lon float64 }{
		"stop_A": {lat: 37.7749, lon: -122.4194},
		"stop_B": {lat: 37.7849, lon: -122.4094},
	}
	stops := []gtfsdb.StopTime{{StopID: "stop_A"}, {StopID: "stop_B"}, {StopID: "stop_A"}}
	leg := utils.Distance(37.7749, -122.4194, 37.7849, -122.4094)

	tests := []struct {
		name        string
		shapePoints []gtfs.ShapePoint
	}{
		{name: "no shape"},
		{name: "one-point shape", shapePoints: []gtfs.ShapePoint{{Latitude: 37.7749, Longitude: -122.4194}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := api.calculateBatchStopDistances(stops, tt.shapePoints, stopCoords, "agency_1")

			require.Len(t, results, 3)
			assert.Zero(t, results[0].DistanceAlongTrip)
			assert.InDelta(t, leg, results[1].DistanceAlongTrip, 0.01)
			assert.InDelta(t, 2*leg, results[2].DistanceAlongTrip, 0.01)
		})
	}
}

// TestBuildStopTimesList_ErrorHandling tests error handling when batch query fails
func TestBuildStopTimesList_ErrorHandling(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	// Get real stop times to work with
	trip := mustGetTrip(t, api)

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)

	// Get shape points
	shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, trip.ID)
	require.NoError(t, err)

	shapePoints := make([]gtfs.ShapePoint, len(shapeRows))
	for i, sp := range shapeRows {
		shapePoints[i] = gtfs.ShapePoint{
			Latitude:  sp.Lat,
			Longitude: sp.Lon,
		}
	}

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	t.Run("Normal operation - coordinates found", func(t *testing.T) {
		result := buildStopTimesList(api, ctx, stopTimes, shapePoints, agencyID)

		assert.NotEmpty(t, result, "Should return stop times")
		assert.Equal(t, len(stopTimes), len(result), "Should return same number of stop times")

		// At least some stops should have non-zero distances if shape data is available
		hasNonZeroDistance := false
		for _, st := range result {
			if st.DistanceAlongTrip > 0 {
				hasNonZeroDistance = true
				break
			}
		}
		assert.True(t, hasNonZeroDistance, "At least some stops should have calculated distances")
	})

	t.Run("With invalid stop IDs - graceful degradation", func(t *testing.T) {
		// Create stop times with invalid IDs that won't be found
		invalidStopTimes := []gtfsdb.StopTime{
			{StopID: "invalid-stop-1", ArrivalTime: 100, DepartureTime: 100},
			{StopID: "invalid-stop-2", ArrivalTime: 200, DepartureTime: 200},
		}

		result := buildStopTimesList(api, ctx, invalidStopTimes, shapePoints, agencyID)

		assert.NotEmpty(t, result, "Should still return results")
		assert.Equal(t, len(invalidStopTimes), len(result), "Should return same number of stop times")

		// All distances should be 0 since stops weren't found
		for _, st := range result {
			assert.Equal(t, 0.0, st.DistanceAlongTrip, "Distance should be 0 for unfound stops")
		}
	})

	t.Run("Empty shape points - stop to stop distances", func(t *testing.T) {
		emptyShape := []gtfs.ShapePoint{}

		result := buildStopTimesList(api, ctx, stopTimes, emptyShape, agencyID)

		assert.NotEmpty(t, result, "Should return stop times")
		assert.Equal(t, len(stopTimes), len(result), "Should return same number of stop times")

		// Distances are measured stop to stop with no shape data
		assert.Zero(t, result[0].DistanceAlongTrip)
		assert.Positive(t, result[len(result)-1].DistanceAlongTrip)
	})
}

func TestBuildTripStatus_VehicleWithPosition_FindsStops(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	// Find a trip with stop times so we can exercise the stop-finding branch
	var tripID string
	var stopTimes []gtfsdb.StopTime
	for _, trip := range trips {
		st, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
		if err == nil && len(st) >= 2 {
			tripID = trip.ID
			stopTimes = st
			break
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with at least 2 stop times")

	// Look up coordinates for the first stop so the vehicle is nearby
	firstStopID := stopTimes[0].StopID
	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{firstStopID})
	require.NoError(t, err)
	require.NotEmpty(t, stops)

	lat := float32(stops[0].Lat)
	lon := float32(stops[0].Lon)

	routeID := trips[0].RouteID
	vehicleID := "VEHICLE_POS_TEST"

	// Set currentTime during the trip using the first stop's arrival time
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	arrivalSeconds := utils.EffectiveStopTimeSeconds(stopTimes[0].ArrivalTime, stopTimes[0].DepartureTime)
	currentTime := serviceDate.Add(time.Duration(arrivalSeconds) * time.Second)

	// Pin Timestamp to currentTime so the vehicle reads as fresh against the fixed serviceDate.
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripID, routeID, internalgtfs.MockVehicleOptions{
		Timestamp: &currentTime,
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
	})

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	// Vehicle has position, so the stop-finding code should have run and found stops
	assert.NotEmpty(t, status.ClosestStop, "ClosestStop should be populated when vehicle has position")
	assert.NotEmpty(t, status.NextStop, "NextStop should be populated when vehicle has position and is not at last stop")

	// Vehicle is fresh, so status should reflect real-time data
	assert.Equal(t, "SCHEDULED", status.Status)
	assert.Equal(t, "in_progress", status.Phase)
	require.NotNil(t, status.LastKnownLocation, "LastKnownLocation should be set from vehicle position")
	assert.NotZero(t, status.LastKnownLocation.Lat, "LastKnownLocation should be set from vehicle position")
}

func TestBuildTripStatus_ScheduleDeviation_SetsPredicted(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trip := mustGetTrip(t, api)
	tripID := trip.ID
	routeID := trip.RouteID

	// Add a trip update with a 120-second delay (no vehicle, just trip update)
	delay := 120 * time.Second
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{ID: runTripID(tripID, serviceDate), Delay: &delay})

	currentTime := serviceDate.Add(8 * time.Hour)

	api.GtfsManager.MockAddAgency(agencyID, agencies[0].Name)
	api.GtfsManager.MockAddRoute(routeID, agencyID, routeID)
	api.GtfsManager.MockAddTrip(tripID, agencyID, routeID)

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	require.NotZero(t, status.ScheduleDeviation)
	assert.Equal(t, 120, status.ScheduleDeviation, "ScheduleDeviation should reflect the trip update delay")
	assert.True(t, status.Predicted, "Predicted should be true when trip update exists")
	assert.False(t, status.Scheduled, "Scheduled should be false when predicted is true")
}

func TestBuildTripStatus_NoRealtimeData_SetsScheduled(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trip := mustGetTrip(t, api)
	tripID := trip.ID

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := serviceDate.Add(8 * time.Hour)

	// No vehicle, no trip updates — purely scheduled
	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	assert.Equal(t, 0, status.ScheduleDeviation, "ScheduleDeviation should be 0 with no real-time data")
	assert.False(t, status.Predicted, "Predicted should be false with no real-time data")
	assert.True(t, status.Scheduled, "Scheduled should be true with no real-time data")
	assert.Equal(t, "default", status.Status)
	assert.Equal(t, "scheduled", status.Phase)
}

func TestBuildTripStatus_ShapeData_ComputesDistanceAlongTrip(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	// Find a trip that has both shape data and stop times
	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	var tripID, routeID string
	for _, trip := range trips {
		shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, trip.ID)
		if err == nil && len(shapeRows) > 1 {
			st, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
			if err == nil && len(st) >= 2 {
				tripID = trip.ID
				routeID = trip.RouteID
				break
			}
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with shape data and stop times")

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)

	// Load the shape and pin the vehicle to a specific shape vertex so the
	// projection has a geometrically-defined expected value: at vertex i the
	// perpendicular distance to segments [i-1,i] and [i,i+1] is zero, so
	// projectVehicleDistanceOnShape must return exactly cumulativeDistances[i]
	// (up to haversine rounding). This lets the assertion below check the
	// value directly with InDelta instead of a fragile float NotEqual against
	// the schedule.
	shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, tripID)
	require.NoError(t, err)
	require.Greater(t, len(shapeRows), 1, "shape must have at least two points")
	shapePoints := shapeRowsToPoints(shapeRows)
	cumulativeDistances := preCalculateCumulativeDistances(shapePoints)
	shapeMidIdx := len(shapePoints) / 2
	expectedProjection := cumulativeDistances[shapeMidIdx]

	lat := float32(shapePoints[shapeMidIdx].Latitude)
	lon := float32(shapePoints[shapeMidIdx].Longitude)
	vehicleID := "VEHICLE_SHAPE_TEST"

	// currentTime is anchored to a mid-route stop so the block snapshot is
	// InRange and picks tripID as its ActiveTripID -- the tier-1 GPS branch
	// only fires when snap.ActiveTripID == vehicle.Trip.ID.ID.
	midStopIdx := len(stopTimes) / 2
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	arrivalSeconds := utils.EffectiveStopTimeSeconds(stopTimes[midStopIdx].ArrivalTime, stopTimes[midStopIdx].DepartureTime)
	currentTime := serviceDate.Add(time.Duration(arrivalSeconds) * time.Second)

	// Pin Timestamp to currentTime so the vehicle reads as fresh against the fixed serviceDate.
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripID, routeID, internalgtfs.MockVehicleOptions{
		Timestamp: &currentTime,
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
	})

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	require.NotZero(t, status.TotalDistanceAlongTrip)
	assert.Greater(t, status.TotalDistanceAlongTrip, float64(0), "TotalDistanceAlongTrip should be > 0 with shape data")
	assert.Greater(t, status.ScheduledDistanceAlongTrip, float64(0),
		"ScheduledDistanceAlongTrip should be > 0 for a vehicle mid-route")
	assert.Less(t, status.ScheduledDistanceAlongTrip, status.TotalDistanceAlongTrip,
		"ScheduledDistanceAlongTrip should be less than total for a mid-route vehicle")
	// distanceAlongTrip is the LIVE (GPS-derived) position. Vehicle GPS sits
	// exactly on shape vertex shapeMidIdx, snap.ActiveTripID matches the
	// vehicle's declared trip, and the vehicle is fresh -- the tier-1 GPS
	// branch fires and projectVehicleDistanceOnShape must return
	// cumulativeDistances[shapeMidIdx] (± ~1m for haversine rounding).
	assert.Greater(t, status.DistanceAlongTrip, float64(0),
		"distanceAlongTrip must be GPS-derived and > 0 when vehicle position projects onto the active trip's shape")
	assert.InDelta(t, expectedProjection, status.DistanceAlongTrip, 1.0,
		"distanceAlongTrip must equal the shape's cumulative distance at the vehicle's GPS point "+
			"(expected=%.2f, got=%.2f); a schedule-value copy would land at %.2f",
		expectedProjection, status.DistanceAlongTrip, status.ScheduledDistanceAlongTrip)
}

// TestBuildTripStatus_ShapeData_ProjectionFailureFallsBackToScheduled exercises
// the tier-2 fallback in trips_helper.go: when projectVehicleDistanceOnShape
// cannot fit the vehicle onto the active-trip shape (here forced by placing
// the GPS point well past the >200m off-route guard), gpsAssigned stays false
// and status.DistanceAlongTrip is filled with snap.ActiveTripScheduledDistance
// -- collapsing the two fields into one number rather than emitting a
// catastrophically wrong live position.
func TestBuildTripStatus_ShapeData_ProjectionFailureFallsBackToScheduled(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	var tripID, routeID string
	for _, trip := range trips {
		shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, trip.ID)
		if err == nil && len(shapeRows) > 1 {
			st, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
			if err == nil && len(st) >= 2 {
				tripID = trip.ID
				routeID = trip.RouteID
				break
			}
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with shape data and stop times")

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)

	midIdx := len(stopTimes) / 2
	midStopID := stopTimes[midIdx].StopID
	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{midStopID})
	require.NoError(t, err)
	require.NotEmpty(t, stops)

	// Offset the vehicle far enough that no shape segment can plausibly be
	// within projectVehicleDistanceOnShape's 200m guard even for a loopy
	// route: +5 degrees of latitude is ~555 km, well outside any shape's
	// reach. The projection returns ok=false and the code must fall back
	// to snap.ActiveTripScheduledDistance.
	offRouteLat := float32(stops[0].Lat + 5.0)
	offRouteLon := float32(stops[0].Lon + 5.0)

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	arrivalSeconds := utils.EffectiveStopTimeSeconds(stopTimes[midIdx].ArrivalTime, stopTimes[midIdx].DepartureTime)
	currentTime := serviceDate.Add(time.Duration(arrivalSeconds) * time.Second)

	api.GtfsManager.MockAddVehicleWithOptions("VEHICLE_OFF_ROUTE", tripID, routeID, internalgtfs.MockVehicleOptions{
		Timestamp: &currentTime,
		Position: &gtfs.Position{
			Latitude:  &offRouteLat,
			Longitude: &offRouteLon,
		},
	})

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	require.Greater(t, status.ScheduledDistanceAlongTrip, float64(0),
		"precondition: mid-route position must produce a positive scheduled distance")
	// Projection fails → tier-2 fallback: distanceAlongTrip is filled from
	// snap.ActiveTripScheduledDistance, which is the same value already
	// assigned to scheduledDistanceAlongTrip.
	assert.Equal(t, status.ScheduledDistanceAlongTrip, status.DistanceAlongTrip,
		"projection failure must fall back to snap.ActiveTripScheduledDistance -- "+
			"distanceAlongTrip should equal scheduledDistanceAlongTrip, not stay at 0")
}

func TestBuildTripStatus_VehicleIDFormat(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agencyStatic := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)

	tripID := trip.ID
	agencyID := agencyStatic.ID
	vehicleID := "MOCK_VEHICLE_1"
	routeID := utils.FormCombinedID(agencyID, trip.RouteID)

	api.GtfsManager.MockAddAgency(agencyID, "unitrans")
	api.GtfsManager.MockAddRoute(routeID, agencyID, routeID)
	api.GtfsManager.MockAddTrip(tripID, agencyID, routeID)
	api.GtfsManager.MockAddVehicle(vehicleID, tripID, routeID)
	ctx := context.Background()

	currentTime := time.Now()
	model, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, currentTime, currentTime, nil)

	assert.NoError(t, err)
	assert.NotEmpty(t, model)
	assert.Equal(t, utils.FormCombinedID(agencyID, vehicleID), model.VehicleID,
		"tripStatus.vehicleId must be the combined {agencyId}_{vehicleId} form "+
			"required by the OBA spec (arrivals-and-departures-for-stop / "+
			"arrival-and-departure-for-stop / trip-details).")
}

func makeStopTimePtrs(stops []gtfsdb.StopTime) []*gtfsdb.StopTime {
	ptrs := make([]*gtfsdb.StopTime, len(stops))
	for i := range stops {
		ptrs[i] = &stops[i]
	}
	return ptrs
}

func secondsToNanos(s int64) int64 { return s * int64(time.Second) }

func TestFindClosestStopByTimeWithDelays_NoDelays(t *testing.T) {
	// serviceDate at midnight UTC; currentTime = 08:00:00 UTC
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := []gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600)}, // 07:00
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600)}, // 08:00 — exact match
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600)}, // 09:00
	}

	stopID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), StopDelays{})
	assert.Equal(t, "s2", stopID)
}

func TestFindClosestStopByTimeWithDelays_WithDelay(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := []gtfsdb.StopTime{
		{StopID: "s1", DepartureTime: secondsToNanos(7 * 3600)}, // scheduled 07:00
		{StopID: "s2", DepartureTime: secondsToNanos(9 * 3600)}, // scheduled 09:00
	}
	// delay of +60 minutes pushes s1 to 08:00 — closest to currentTime
	delays := StopDelays{byStopID: map[string]StopDelayInfo{
		"s1": {DepartureDelay: 3600},
	}}

	stopID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), delays)
	assert.Equal(t, "s1", stopID)
}

func TestFindClosestStopByTimeWithDelays_MidnightStop(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := serviceDate

	stops := []gtfsdb.StopTime{
		{StopID: "midnight", ArrivalTime: 0, DepartureTime: 0},
		{StopID: "later", ArrivalTime: secondsToNanos(3600), DepartureTime: secondsToNanos(3600)},
	}

	stopID, offset := findClosestStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), StopDelays{})
	assert.Equal(t, "midnight", stopID)
	assert.Equal(t, 0, offset)
}

func TestDelayedStopTimeSeconds_MidnightDepartureDelay(t *testing.T) {
	st := &gtfsdb.StopTime{StopID: "midnight", StopSequence: 1}
	delays := StopDelays{byStopID: map[string]StopDelayInfo{
		"midnight": {DepartureDelay: 120},
	}}

	got, ok := delayedStopTimeSeconds(st, delays)
	assert.True(t, ok)
	assert.Equal(t, int64(120), got)
}

func TestFindClosestStopByTimeWithDelays_EmptyStops(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stopID, offset := findClosestStopByTimeWithDelays(currentTime, serviceDate, nil, StopDelays{})
	assert.Equal(t, "", stopID)
	assert.Equal(t, 0, offset)
}

func TestFindNextStopByTimeWithDelays_NoDelays(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := []gtfsdb.StopTime{
		{StopID: "s1", DepartureTime: secondsToNanos(7 * 3600)},  // past
		{StopID: "s2", DepartureTime: secondsToNanos(9 * 3600)},  // first future stop
		{StopID: "s3", DepartureTime: secondsToNanos(10 * 3600)}, // later future
	}

	stopID, offset := findNextStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), StopDelays{})
	assert.Equal(t, "s2", stopID)
	assert.Equal(t, 3600, offset, "offset should be 3600 seconds (1 hour)")
}

func TestFindNextStopByTimeWithDelays_AllStopsPast(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 23, 0, 0, 0, time.UTC)

	stops := []gtfsdb.StopTime{
		{StopID: "s1", DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", DepartureTime: secondsToNanos(9 * 3600)},
	}

	stopID, _ := findNextStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), StopDelays{})
	assert.Equal(t, "", stopID, "no next stop when all are in the past")
}

func TestFindNextStopByTimeWithDelays_WithDelay(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 30, 0, 0, time.UTC)

	stops := []gtfsdb.StopTime{
		{StopID: "s1", DepartureTime: secondsToNanos(8 * 3600)}, // scheduled 08:00
	}
	// +90 minute delay pushes it to 09:30, making it the next stop
	delays := StopDelays{byStopID: map[string]StopDelayInfo{
		"s1": {DepartureDelay: 90 * 60},
	}}

	stopID, offset := findNextStopByTimeWithDelays(currentTime, serviceDate, makeStopTimePtrs(stops), delays)
	assert.Equal(t, "s1", stopID)
	// predicted arrival = 09:30 - current 08:30 = 3600s
	assert.Equal(t, 3600, offset)
}

func TestFillStopsFromSchedule_BeforeAllStops(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)

	agencyID := agencies[0].ID
	tripID := trip.ID

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)

	// Set currentTime well before the first stop
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := serviceDate.Add(time.Second) // 00:00:01 — before any stop

	status := models.NewTripStatus()
	api.fillStopsFromSchedule(ctx, status, tripID, currentTime, serviceDate, agencyID, nil)

	// When before all stops, NextStop should be the first stop
	assert.NotEmpty(t, status.NextStop, "NextStop should be set when currentTime is before all stops")
}

func TestFillStopsFromSchedule_AfterAllStops(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)

	agencyID := agencies[0].ID
	tripID := trip.ID

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)

	// Set currentTime well past the last stop (next day)
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := serviceDate.Add(30 * time.Hour)

	status := models.NewTripStatus()
	api.fillStopsFromSchedule(ctx, status, tripID, currentTime, serviceDate, agencyID, nil)

	// When past all stops, ClosestStop should be the last stop
	assert.NotEmpty(t, status.ClosestStop, "ClosestStop should be set to last stop when past all stops")
	assert.Empty(t, status.NextStop, "NextStop should be empty when past all stops")
}

func TestFillStopsFromSchedule_InvalidTripID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	status := models.NewTripStatus()

	// Should not panic or set any stops for an invalid trip
	api.fillStopsFromSchedule(ctx, status, "non-existent-trip", serviceDate, serviceDate, "any-agency", nil)

	assert.Empty(t, status.ClosestStop)
	assert.Empty(t, status.NextStop)
}

func TestCalculateOffsetForStop_MatchingStop(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	offset := api.calculateOffsetForStop("s2", stops, currentTime, serviceDate, 0)
	// predicted arrival = 28800 + 0 = 28800; current = 28800; offset = 0
	assert.Equal(t, 0, offset, "on-time vehicle at exact stop time should have offset 0")
}

func TestCalculateOffsetForStop_NonMatchingStop(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
	})

	offset := api.calculateOffsetForStop("nonexistent", stops, currentTime, serviceDate, 0)
	assert.Equal(t, 0, offset, "non-matching stop should return 0")
}

func TestCalculateOffsetForStop_WithDeviation(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
	})

	// 5-minute late deviation
	offset := api.calculateOffsetForStop("s1", stops, currentTime, serviceDate, 300)
	// predicted arrival = 28800 + 300 = 29100; current = 28800; offset = 300
	assert.Equal(t, 300, offset, "offset should reflect 5-minute delay")
}

func TestCalculateOffsetForStop_EmptyStops(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	offset := api.calculateOffsetForStop("s1", nil, currentTime, serviceDate, 0)
	assert.Equal(t, 0, offset, "empty stop times should return 0")
}

func TestFindNextStopAfter_MidTrip(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	nextStopID, nextOffset := api.findNextStopAfter("s2", stops, currentTime, serviceDate, 0)
	assert.Equal(t, "s3", nextStopID, "next stop after s2 should be s3")
	// predicted arrival for s3 = 32400 + 0 = 32400; current = 28800; offset = 3600
	assert.Equal(t, 3600, nextOffset, "offset should be 1 hour")
}

func TestFindNextStopAfter_LastStop(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	nextStopID, nextOffset := api.findNextStopAfter("s2", stops, currentTime, serviceDate, 0)
	assert.Empty(t, nextStopID, "no next stop after last stop")
	assert.Equal(t, 0, nextOffset, "offset should be 0 when no next stop")
}

func TestFindNextStopAfter_WithDeviation(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
	})

	// 5-minute late deviation
	nextStopID, nextOffset := api.findNextStopAfter("s1", stops, currentTime, serviceDate, 300)
	assert.Equal(t, "s2", nextStopID)
	// predicted arrival for s2 = 28800 + 300 = 29100; current = 28800; offset = 300
	assert.Equal(t, 300, nextOffset, "offset should include schedule deviation")
}

func TestFindNextStopAfter_NonMatchingStop(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
	})

	nextStopID, nextOffset := api.findNextStopAfter("nonexistent", stops, currentTime, serviceDate, 0)
	assert.Empty(t, nextStopID, "non-matching stop should return empty")
	assert.Equal(t, 0, nextOffset)
}

func TestFindNextStopAfter_EmptyStops(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	nextStopID, nextOffset := api.findNextStopAfter("s1", nil, currentTime, serviceDate, 0)
	assert.Empty(t, nextStopID, "empty stops should return empty")
	assert.Equal(t, 0, nextOffset)
}

func TestBuildTripStatus_VehicleWithStopID_FindsStops(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	// Find a trip with at least 3 stop times so we can place the vehicle mid-trip
	var tripID string
	var stopTimes []gtfsdb.StopTime
	for _, trip := range trips {
		st, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
		if err == nil && len(st) >= 3 {
			tripID = trip.ID
			stopTimes = st
			break
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with at least 3 stop times")

	// Use the middle stop so there is both a closest and a next stop
	midIdx := len(stopTimes) / 2
	midStopID := stopTimes[midIdx].StopID

	// Look up coordinates for the mid stop
	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{midStopID})
	require.NoError(t, err)
	require.NotEmpty(t, stops)

	lat := float32(stops[0].Lat)
	lon := float32(stops[0].Lon)

	routeID := trips[0].RouteID
	vehicleID := "VEHICLE_STOPID_TEST"

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	arrivalSeconds := utils.EffectiveStopTimeSeconds(stopTimes[midIdx].ArrivalTime, stopTimes[midIdx].DepartureTime)
	currentTime := serviceDate.Add(time.Duration(arrivalSeconds) * time.Second)

	// Mark the vehicle as STOPPED_AT to exercise the StopID + isStoppedAt branch.
	// Pin Timestamp to currentTime so the vehicle reads as fresh against the fixed serviceDate.
	stoppedAt := gtfs.CurrentStatus(1)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripID, routeID, internalgtfs.MockVehicleOptions{
		Timestamp: &currentTime,
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
		StopID:        &midStopID,
		CurrentStatus: &stoppedAt,
	})

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	// The StopID branch should have identified the closest stop
	assert.NotEmpty(t, status.ClosestStop, "ClosestStop should be populated when vehicle has StopID")
	assert.Contains(t, status.ClosestStop, midStopID,
		"ClosestStop should contain the vehicle's reported StopID")

	// Because the vehicle is STOPPED_AT a mid-trip stop, NextStop should be the following stop
	if midIdx+1 < len(stopTimes) {
		assert.NotEmpty(t, status.NextStop, "NextStop should be populated when stopped at a mid-trip stop")
		assert.Contains(t, status.NextStop, stopTimes[midIdx+1].StopID,
			"NextStop should be the stop after the vehicle's current stop")
	}

	// Vehicle is fresh so status/phase reflect ScheduleRelationship (SCHEDULED → "SCHEDULED"/"in_progress"),
	// not CurrentStatus. CurrentStatus only affects the stop-finding branch, not GetVehicleStatusAndPhase.
	assert.Equal(t, "SCHEDULED", status.Status)
	assert.Equal(t, "in_progress", status.Phase)
	require.NotNil(t, status.LastKnownLocation, "LastKnownLocation should be set from vehicle position")
	assert.NotZero(t, status.LastKnownLocation.Lat, "LastKnownLocation should be set from vehicle position")
}
func TestBuildTripStatus_PreResolvedVehicle(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	var tripID string
	var stopTimes []gtfsdb.StopTime
	for _, trip := range trips {
		st, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
		if err == nil && len(st) >= 2 {
			tripID = trip.ID
			stopTimes = st
			break
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with at least 2 stop times")

	lat := float32(37.3)
	lon := float32(-121.9)
	vehicleID := "PRE_RESOLVED_VEHICLE"

	vehicle := &gtfs.Vehicle{
		ID: &gtfs.VehicleID{ID: vehicleID},
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ID: tripID},
		},
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
	}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	arrivalSeconds := utils.EffectiveStopTimeSeconds(stopTimes[0].ArrivalTime, stopTimes[0].DepartureTime)
	currentTime := serviceDate.Add(time.Duration(arrivalSeconds) * time.Second)

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	assert.Equal(t, utils.FormCombinedID(agencyID, vehicleID), status.VehicleID,
		"tripStatus.vehicleId must be the combined {agencyId}_{vehicleId} "+
			"form required by the OBA spec; downstream handlers parse it back "+
			"with utils.ExtractAgencyIDAndCodeID.")

	require.NotNil(t, status.LastKnownLocation)
	assert.InDelta(t, float64(lat), status.LastKnownLocation.Lat, 0.001)
	assert.InDelta(t, float64(lon), status.LastKnownLocation.Lon, 0.001)

	assert.Equal(t, utils.FormCombinedID(agencyID, tripID), status.ActiveTripID)
}

func TestBuildTripStatus_CanceledTrip(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	trip := mustGetTrip(t, api)
	tripID := trip.ID

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC)

	// Pin Timestamp to currentTime so the vehicle reads as fresh against the fixed serviceDate.
	canceledRelationship := gtfsrt.TripDescriptor_CANCELED
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "canceled-vehicle"},
		Timestamp: &currentTime,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{
				ID:                   tripID,
				ScheduleRelationship: canceledRelationship,
			},
		},
	}

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)

	assert.Equal(t, "CANCELED", status.Status, "CANCELED vehicle must produce CANCELED status")
	assert.Empty(t, status.Phase, "CANCELED trips have no phase")
	assert.Empty(t, status.ClosestStop, "CANCELED trips must not have a closest stop")
	assert.Empty(t, status.NextStop, "CANCELED trips must not have a next stop")
	assert.Zero(t, status.DistanceAlongTrip, "CANCELED trips must not have distance calculations")
	assert.Zero(t, status.TotalDistanceAlongTrip, "CANCELED trips must not have total distance calculations")
}

// TestBuildTripStatus_CanceledTrip_BlockTripSequence guards against a regression where
// BuildTripStatus's CANCELED early-return skipped the BlockTripSequence assignment,
// silently reporting 0 instead of the trip's real position in its block.
func TestBuildTripStatus_CanceledTrip_BlockTripSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	agencyID := agencies[0].ID

	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, time.UTC)

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips)

	// Find a trip that is NOT first in its block's active sequence, so a
	// silently-zeroed BlockTripSequence is distinguishable from a correct one.
	var tripID string
	seenBlocks := make(map[string]bool)
	for _, trip := range trips {
		tripRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, trip.ID)
		if err != nil || !tripRow.BlockID.Valid || tripRow.BlockID.String == "" {
			continue
		}
		bid := tripRow.BlockID.String
		if seenBlocks[bid] {
			continue
		}
		seenBlocks[bid] = true

		blockTrips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByBlockID(ctx, nulls.String(bid))
		if err != nil {
			continue
		}

		var activeTripIDs []string
		for _, bt := range blockTrips {
			isActive, err := api.GtfsManager.IsServiceActiveOnDate(ctx, bt.ServiceID, serviceDate)
			if err != nil || isActive == 0 {
				continue
			}
			activeTripIDs = append(activeTripIDs, bt.ID)
		}

		for _, candidate := range activeTripIDs {
			if api.calculateBlockTripSequence(ctx, candidate, serviceDate) > 0 {
				tripID = candidate
				break
			}
		}
		if tripID != "" {
			break
		}
	}
	require.NotEmpty(t, tripID, "Need a trip with a non-zero block trip sequence in test data")

	expectedSequence := api.calculateBlockTripSequence(ctx, tripID, serviceDate)
	require.Greater(t, expectedSequence, 0)

	currentTime := time.Date(2024, 11, 4, 9, 0, 0, 0, time.UTC)
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "canceled-vehicle"},
		Timestamp: &currentTime,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{
				ID:                   tripID,
				ScheduleRelationship: gtfsrt.TripDescriptor_CANCELED,
			},
		},
	}

	status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, nil)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.Equal(t, "CANCELED", status.Status)

	assert.Equal(t, expectedSequence, status.BlockTripSequence,
		"CANCELED trips must still report their real block trip sequence, not the zero value")
}

// BenchmarkDistanceToLineSegment benchmarks the line segment distance calculation
func BenchmarkDistanceToLineSegment(b *testing.B) {
	px, py := 0.5, 1.0
	x1, y1 := 0.0, 0.0
	x2, y2 := 1.0, 0.0

	b.ResetTimer()
	for b.Loop() {
		_, _ = distanceToLineSegment(px, py, x1, y1, x2, y2)
	}
}

// BenchmarkBuildTripSchedule benchmarks the full trip schedule building (includes all distance calculations)
func BenchmarkBuildTripSchedule(b *testing.B) {
	t := &testing.T{}
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	// Find a trip
	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	if err != nil {
		b.Fatal(err)
	}
	if len(trips) == 0 {
		b.Skip("No trips available")
	}

	trip := trips[0]
	tripRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, trip.ID)
	if err != nil {
		b.Skip("Could not get trip")
	}

	agencies := mustGetAgencies(t, api)
	if len(agencies) == 0 {
		b.Skip("No agencies available")
	}
	agencyID := agencies[0].ID

	// Get timezone for service date
	loc, err := time.LoadLocation(agencies[0].Timezone)
	if err != nil {
		b.Skip("Could not get timezone")
	}

	serviceDate := time.Now().In(loc)

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		_, _ = api.BuildTripSchedule(ctx, agencyID, serviceDate, &tripRow, loc, serviceDate)
	}
}

// BenchmarkBuildTripSchedule_VaryingShapeSize benchmarks with different shape sizes
func BenchmarkBuildTripSchedule_VaryingShapeSize(b *testing.B) {
	t := &testing.T{}
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	if err != nil {
		b.Fatal(err)
	}
	if len(trips) == 0 {
		b.Skip("No trips available")
	}

	agencies := mustGetAgencies(t, api)
	if len(agencies) == 0 {
		b.Skip("No agencies available")
	}
	agencyID := agencies[0].ID

	loc, err := time.LoadLocation(agencies[0].Timezone)
	if err != nil {
		b.Skip("Could not get timezone")
	}
	serviceDate := time.Now().In(loc)

	// Find trips with different numbers of shape points
	type tripInfo struct {
		trip        *gtfsdb.Trip
		shapePoints int
	}

	var testTrips []tripInfo

	for _, trip := range trips {
		tripRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, trip.ID)
		if err != nil {
			continue
		}

		shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, trip.ID)
		if err != nil || len(shapeRows) == 0 {
			continue
		}

		testTrips = append(testTrips, tripInfo{
			trip:        &tripRow,
			shapePoints: len(shapeRows),
		})

		if len(testTrips) >= 5 {
			break
		}
	}

	if len(testTrips) == 0 {
		b.Skip("No trips with shape data available")
	}

	for _, ti := range testTrips {
		b.Run(fmt.Sprintf("ShapePoints_%d", ti.shapePoints), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = api.BuildTripSchedule(ctx, agencyID, serviceDate, ti.trip, loc, serviceDate)
			}
		})
	}
}

// Helper to generate large datasets for benchmarking
func generateBenchmarkData() ([]gtfs.ShapePoint, []gtfsdb.StopTime, map[string]struct{ lat, lon float64 }) {
	shapeSize := 10000 // 10k shape points
	stopsSize := 100   // 100 stops

	shapePoints := make([]gtfs.ShapePoint, shapeSize)
	for i := range shapeSize {
		shapePoints[i] = gtfs.ShapePoint{
			Latitude:  40.0 + (float64(i) * 0.0001),
			Longitude: -74.0 + (float64(i) * 0.0001),
		}
	}

	stopTimes := make([]gtfsdb.StopTime, stopsSize)
	stopCoords := make(map[string]struct{ lat, lon float64 })

	for i := range stopsSize {
		stopID := fmt.Sprintf("stop_%d", i)
		// Place stops sequentially along the route
		idx := i * (shapeSize / stopsSize)

		stopTimes[i] = gtfsdb.StopTime{StopID: stopID}
		stopCoords[stopID] = struct{ lat, lon float64 }{
			lat: shapePoints[idx].Latitude,
			lon: shapePoints[idx].Longitude,
		}
	}

	return shapePoints, stopTimes, stopCoords
}

// BenchmarkOptimized_MonotonicBatch benchmarks the optimized batch distance calculation
func BenchmarkOptimized_MonotonicBatch(b *testing.B) {
	api := &RestAPI{}
	shape, stops, coords := generateBenchmarkData()

	b.ResetTimer()
	for b.Loop() {
		// Single call handles all logic -> O(N+M)
		api.calculateBatchStopDistances(stops, shape, coords, "agency_1")
	}
}

func TestFindClosestStopBySequence_Match(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s into service day

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", StopSequence: 2, ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", StopSequence: 3, ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	stopID, offset := api.findClosestStopBySequence(stops, 2, currentTime, serviceDate, 0)
	assert.Equal(t, "s2", stopID)
	// predicted arrival = 8*3600 + 0(deviation) = 28800; offset = 28800 - 28800 = 0
	assert.Equal(t, 0, offset, "vehicle at on-time stop means offset == 0")
}

func TestFindClosestStopBySequence_WithDeviation(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
	})

	// Vehicle is 5 minutes late
	stopID, offset := api.findClosestStopBySequence(stops, 1, currentTime, serviceDate, 300)
	assert.Equal(t, "s1", stopID)
	// predicted arrival = 8*3600 + 300 = 29100; current = 28800; offset = 300
	assert.Equal(t, 300, offset, "offset should reflect 5-minute delay")
}

func TestFindClosestStopBySequence_NoMatch(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(8 * 3600)},
	})

	stopID, offset := api.findClosestStopBySequence(stops, 99, currentTime, serviceDate, 0)
	assert.Empty(t, stopID, "no stop should match sequence 99")
	assert.Equal(t, 0, offset)
}

func TestFindNextStopBySequence_InTransit(t *testing.T) {
	api := &RestAPI{}
	ctx := context.Background()

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", StopSequence: 2, ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", StopSequence: 3, ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	// Vehicle is IN_TRANSIT_TO (CurrentStatus 2 = the default for nil)
	inTransit := gtfs.CurrentStatus(2)
	vehicle := &gtfs.Vehicle{CurrentStatus: &inTransit}

	// When in transit, the current sequence stop IS the next stop
	stopID, offset := api.findNextStopBySequence(ctx, stops, 2, currentTime, serviceDate, 0, vehicle, "trip1")
	assert.Equal(t, "s2", stopID)
	assert.Equal(t, 0, offset)
}

func TestFindNextStopBySequence_StoppedAt(t *testing.T) {
	api := &RestAPI{}
	ctx := context.Background()

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", StopSequence: 2, ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", StopSequence: 3, ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	// Vehicle is STOPPED_AT (CurrentStatus 1) at stop sequence 2
	stoppedAt := gtfs.CurrentStatus(1)
	vehicle := &gtfs.Vehicle{CurrentStatus: &stoppedAt}

	stopID, offset := api.findNextStopBySequence(ctx, stops, 2, currentTime, serviceDate, 0, vehicle, "trip1")
	// Stopped at s2, so next stop should be s3
	assert.Equal(t, "s3", stopID)
	// s3 arrival = 9*3600 + 0(deviation) = 32400; current = 28800; offset = 3600
	assert.Equal(t, 3600, offset)
}

func TestFindNextStopBySequence_StoppedAtLastStop(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s2", StopSequence: 2, ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	stoppedAt := gtfs.CurrentStatus(1)
	vehicle := &gtfs.Vehicle{CurrentStatus: &stoppedAt}

	// Stopped at last stop (sequence 2), no next stop in this trip
	// because "trip1" doesn't exist in the DB. So we expect empty.
	stopID, _ := api.findNextStopBySequence(ctx, stops, 2, currentTime, serviceDate, 0, vehicle, "trip1")
	assert.Empty(t, stopID, "no next stop when stopped at last stop of trip without block continuation")
}

func TestFindNextStopBySequence_NoMatch(t *testing.T) {
	api := &RestAPI{}
	ctx := context.Background()

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", StopSequence: 1, ArrivalTime: secondsToNanos(8 * 3600)},
	})

	stopID, offset := api.findNextStopBySequence(ctx, stops, 99, currentTime, serviceDate, 0, nil, "trip1")
	assert.Empty(t, stopID)
	assert.Equal(t, 0, offset)
}

func TestFindStopsByScheduleDeviation_OnTime(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC) // 28800s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	closestStopID, closestOffset, nextStopID, nextOffset := api.findStopsByScheduleDeviation(stops, currentTime, serviceDate, 0)

	// With 0 deviation, effective schedule time = 28800 = 8*3600 → closest is s2
	assert.Equal(t, "s2", closestStopID)
	// predicted arrival for s2 = 28800 + 0 = 28800; current = 28800; offset = 0
	assert.Equal(t, 0, closestOffset)
	// Next stop after s2 is s3
	assert.Equal(t, "s3", nextStopID)
	// predicted arrival for s3 = 32400 + 0 = 32400; current = 28800; offset = 3600
	assert.Equal(t, 3600, nextOffset)
}

func TestFindStopsByScheduleDeviation_Late(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 5, 0, 0, time.UTC) // 28800 + 300 = 29100s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	// Vehicle is 5 minutes late (300s deviation)
	// effectiveScheduleTime = 29100 - 300 = 28800 → closest is still s2
	closestStopID, closestOffset, nextStopID, nextOffset := api.findStopsByScheduleDeviation(stops, currentTime, serviceDate, 300)

	assert.Equal(t, "s2", closestStopID)
	// predicted arrival = 28800 + 300 = 29100; current = 29100; offset = 0
	assert.Equal(t, 0, closestOffset)
	assert.Equal(t, "s3", nextStopID)
	// predicted next arrival = 32400 + 300 = 32700; current = 29100; offset = 3600
	assert.Equal(t, 3600, nextOffset)
}

func TestFindStopsByScheduleDeviation_Empty(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	closestStopID, closestOffset, nextStopID, nextOffset := api.findStopsByScheduleDeviation(nil, currentTime, serviceDate, 0)
	assert.Empty(t, closestStopID)
	assert.Equal(t, 0, closestOffset)
	assert.Empty(t, nextStopID)
	assert.Equal(t, 0, nextOffset)
}

func TestFindStopsByScheduleDeviation_LastStop(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC) // 32400s

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	closestStopID, _, nextStopID, _ := api.findStopsByScheduleDeviation(stops, currentTime, serviceDate, 0)
	assert.Equal(t, "s2", closestStopID, "should identify last stop as closest")
	assert.Empty(t, nextStopID, "no next stop after the last one")
}

func TestInterpolateDistanceAtScheduledTime_BetweenStops(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{DepartureTime: secondsToNanos(100), ArrivalTime: secondsToNanos(100)},
		{DepartureTime: secondsToNanos(200), ArrivalTime: secondsToNanos(200)},
	}
	distances := []float64{0.0, 1000.0}

	// Midpoint in time → midpoint in distance
	d := interpolateDistanceAtScheduledTime(150, stopTimes, distances)
	assert.InDelta(t, 500.0, d, 0.01, "midpoint time should give midpoint distance")
}

func TestInterpolateDistanceAtScheduledTime_AtStopBoundaries(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{DepartureTime: secondsToNanos(100), ArrivalTime: secondsToNanos(100)},
		{DepartureTime: secondsToNanos(200), ArrivalTime: secondsToNanos(200)},
		{DepartureTime: secondsToNanos(300), ArrivalTime: secondsToNanos(300)},
	}
	distances := []float64{0.0, 500.0, 1500.0}

	// At exact first departure
	d := interpolateDistanceAtScheduledTime(100, stopTimes, distances)
	assert.InDelta(t, 0.0, d, 0.01, "at first departure should be distance 0")

	// At exact second arrival
	d = interpolateDistanceAtScheduledTime(200, stopTimes, distances)
	assert.InDelta(t, 500.0, d, 0.01, "at second stop should be distance 500")
}

func TestInterpolateDistanceAtScheduledTime_Dwell(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{ArrivalTime: secondsToNanos(100), DepartureTime: secondsToNanos(120)},
		{ArrivalTime: secondsToNanos(200), DepartureTime: secondsToNanos(220)},
		{ArrivalTime: secondsToNanos(300), DepartureTime: secondsToNanos(300)},
	}
	distances := []float64{50, 450, 1250}

	for _, tt := range []struct {
		name string
		time int64
		want float64
	}{
		{"before first arrival", 99, 0},
		{"first arrival", 100, 50},
		{"first dwell", 110, 50},
		{"first departure", 120, 50},
		{"approaching middle stop", 160, 250},
		{"middle arrival", 200, 450},
		{"middle dwell", 210, 450},
		{"middle departure", 220, 450},
		{"leaving middle stop", 260, 850},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, interpolateDistanceAtScheduledTime(tt.time, stopTimes, distances))
		})
	}
}

func TestInterpolateDistanceAtScheduledTime_BeforeFirstStop(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{DepartureTime: secondsToNanos(100), ArrivalTime: secondsToNanos(100)},
		{DepartureTime: secondsToNanos(200), ArrivalTime: secondsToNanos(200)},
	}
	distances := []float64{0.0, 1000.0}

	d := interpolateDistanceAtScheduledTime(50, stopTimes, distances)
	assert.Equal(t, 0.0, d, "before first stop should return 0")
}

func TestInterpolateDistanceAtScheduledTime_AfterLastStop(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{DepartureTime: secondsToNanos(100), ArrivalTime: secondsToNanos(100)},
		{DepartureTime: secondsToNanos(200), ArrivalTime: secondsToNanos(200)},
	}
	distances := []float64{0.0, 1000.0}

	d := interpolateDistanceAtScheduledTime(999, stopTimes, distances)
	assert.Equal(t, 1000.0, d, "after last stop should return total distance")
}

func TestInterpolateDistanceAtScheduledTime_EmptyInput(t *testing.T) {
	assert.Equal(t, 0.0, interpolateDistanceAtScheduledTime(100, nil, nil))
	assert.Equal(t, 0.0, interpolateDistanceAtScheduledTime(100,
		[]gtfsdb.StopTime{{DepartureTime: secondsToNanos(100)}},
		[]float64{0.0, 1.0}), // mismatched lengths
	)
}

func TestInterpolateDistanceAtScheduledTime_MultipleSegments(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{DepartureTime: secondsToNanos(0), ArrivalTime: secondsToNanos(0)},
		{DepartureTime: secondsToNanos(100), ArrivalTime: secondsToNanos(100)},
		{DepartureTime: secondsToNanos(300), ArrivalTime: secondsToNanos(300)},
	}
	distances := []float64{0.0, 500.0, 1500.0}

	// 75% through first segment: time=75 of [0,100] → 75% of [0, 500] = 375
	d := interpolateDistanceAtScheduledTime(75, stopTimes, distances)
	assert.InDelta(t, 375.0, d, 0.01)

	// 50% through second segment: time=200 of [100,300] → 50% of [500, 1500] = 1000
	d = interpolateDistanceAtScheduledTime(200, stopTimes, distances)
	assert.InDelta(t, 1000.0, d, 0.01)
}

// TestFindStopsByScheduleDeviation_Early verifies that a negative deviation (early vehicle)
// produces correct offsets. effectiveScheduleTime = currentSeconds - (-300) = currentSeconds + 300,
// which shifts the "effective" clock forward, making the vehicle appear ahead of schedule.
func TestFindStopsByScheduleDeviation_Early(t *testing.T) {
	api := &RestAPI{}

	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	// currentTime = 08:05 (29100s since midnight)
	currentTime := time.Date(2024, 1, 1, 8, 5, 0, 0, time.UTC)

	stops := makeStopTimePtrs([]gtfsdb.StopTime{
		{StopID: "s1", ArrivalTime: secondsToNanos(7 * 3600), DepartureTime: secondsToNanos(7 * 3600)},
		{StopID: "s2", ArrivalTime: secondsToNanos(8 * 3600), DepartureTime: secondsToNanos(8 * 3600)},
		{StopID: "s3", ArrivalTime: secondsToNanos(9 * 3600), DepartureTime: secondsToNanos(9 * 3600)},
	})

	// Vehicle is 5 minutes early (deviation = -300s).
	// effectiveScheduleTime = 29100 - (-300) = 29400 = 8h10m → closest to s2 (28800s)
	closestStopID, closestOffset, nextStopID, nextOffset := api.findStopsByScheduleDeviation(stops, currentTime, serviceDate, -300)

	assert.Equal(t, "s2", closestStopID, "early vehicle: closest stop should be s2")
	// predicted arrival at s2 = 28800 + (-300) = 28500; current = 29100; offset = -600 (already passed)
	assert.Equal(t, -600, closestOffset, "early vehicle: closestOffset should be negative (stop already passed)")

	assert.Equal(t, "s3", nextStopID, "early vehicle: next stop should be s3")
	// predicted arrival at s3 = 32400 + (-300) = 32100; current = 29100; offset = 3000
	assert.Equal(t, 3000, nextOffset, "early vehicle: nextOffset should reflect earlier predicted arrival")
}

// TestGetFirstStopOfNextTripInBlock_WithBlockContinuation verifies that when a vehicle
// stops at the last stop of a trip that belongs to a block, the function correctly
// returns the first stop of the next trip in that block.
func TestGetFirstStopOfNextTripInBlock_WithBlockContinuation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	// Find a trip that belongs to a block with at least two trips.
	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)
	require.NotEmpty(t, trips, "need at least one trip in test data")

	// Locate a trip that has a block ID and more than one trip in the block.
	var targetTripID string
	for _, trip := range trips {
		if !trip.BlockID.Valid || trip.BlockID.String == "" {
			continue
		}
		blockID := trip.BlockID.String
		count := 0
		for _, other := range trips {
			if other.BlockID.String == blockID {
				count++
			}
		}
		if count >= 2 {
			targetTripID = trip.ID
			break
		}
	}

	if targetTripID == "" {
		t.Skip("no multi-trip block found in test data; skipping block continuation test")
	}

	result := api.getFirstStopOfNextTripInBlock(ctx, targetTripID)
	require.NotNil(t, result, "should find the first stop of the next block trip")
	assert.NotEmpty(t, result.StopID, "returned stop should have a non-empty StopID")
}

// DST boundary tests
//
// These tests verify that closest-stop and next-stop calculations are correct
// during Daylight Saving Time transitions, specifically the "fall back" case
// where the same wall-clock time (e.g. 1:30 AM) occurs twice in one night.
//
// Root issue: GTFS stop_time values are plain wall-clock seconds since midnight.
// CalculateSecondsSinceServiceDate must return matching wall-clock seconds, not
// real elapsed seconds, otherwise the two values diverge by 3600 s during the
// ambiguous DST hour.
//
// DST fallback reference (America/Los_Angeles, 2024-11-03):
//
//	Midnight PDT       = 2024-11-03 00:00 PDT  (Nov 3 07:00 UTC)
//	First  1:30 AM PDT = 2024-11-03 01:30 PDT  (5 400 real s from midnight)
//	Second 1:30 AM PST = 2024-11-03 01:30 PST  (9 000 real s from midnight — same wall-clock)
//
// Construct the second 1:30 AM by subtracting 30 min from unambiguous 2:00 AM PST:
//
//	twoAMAfterFallback := time.Date(2024, 11, 3, 2, 0, 0, 0, la)
//	secondOneThirtyAM  := twoAMAfterFallback.Add(-30 * time.Minute)
//
// ---------------------------------------------------------------------------

func makeStopTime(stopID string, wallClockSeconds int64) *gtfsdb.StopTime {
	nanos := wallClockSeconds * int64(time.Second)
	return &gtfsdb.StopTime{
		StopID:        stopID,
		ArrivalTime:   nanos,
		DepartureTime: nanos,
	}
}

func TestFindClosestStopByTimeWithDelays_DSTFallback(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	serviceDate := time.Date(2024, 11, 3, 0, 0, 0, 0, la)

	stopTimes := []*gtfsdb.StopTime{
		makeStopTime("stop-1am", 3600),   // 1:00 AM = 3 600 s
		makeStopTime("stop-130am", 5400), // 1:30 AM = 5 400 s
		makeStopTime("stop-230am", 9000), // 2:30 AM = 9 000 s
	}

	t.Run("first 1:30 AM (PDT, before fallback) — closest is stop-130am", func(t *testing.T) {
		currentTime := time.Date(2024, 11, 3, 1, 30, 0, 0, la)
		closestID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
		assert.Equal(t, "stop-130am", closestID,
			"at the first 1:30 AM the closest stop should be the 1:30 AM stop")
	})

	t.Run("second 1:30 AM (PST, after fallback) — closest is still stop-130am", func(t *testing.T) {
		// With the old (broken) code this returned stop-230am because real elapsed
		// seconds were 9 000 s, making stop-130am appear 3 600 s in the past.
		// Construct second 1:30 AM via unambiguous anchor: 2:00 AM PST minus 30 min.
		twoAMAfterFallback := time.Date(2024, 11, 3, 2, 0, 0, 0, la)
		currentTime := twoAMAfterFallback.Add(-30 * time.Minute)
		closestID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
		assert.Equal(t, "stop-130am", closestID,
			"at the second 1:30 AM the closest stop must still match the GTFS wall-clock entry")
	})
}

func TestFindNextStopByTimeWithDelays_DSTFallback(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	serviceDate := time.Date(2024, 11, 3, 0, 0, 0, 0, la)

	stopTimes := []*gtfsdb.StopTime{
		makeStopTime("stop-1am", 3600),
		makeStopTime("stop-130am", 5400),
		makeStopTime("stop-230am", 9000),
	}

	t.Run("first 1:30 AM — next stop is stop-230am", func(t *testing.T) {
		currentTime := time.Date(2024, 11, 3, 1, 30, 0, 0, la)
		nextID, _ := findNextStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
		assert.Equal(t, "stop-230am", nextID)
	})

	t.Run("second 1:30 AM — next stop is still stop-230am (not beyond)", func(t *testing.T) {
		// Construct second 1:30 AM PST via unambiguous anchor.
		twoAMAfterFallback := time.Date(2024, 11, 3, 2, 0, 0, 0, la)
		currentTime := twoAMAfterFallback.Add(-30 * time.Minute)
		nextID, _ := findNextStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
		assert.Equal(t, "stop-230am", nextID,
			"after DST fallback the next stop should be 2:30 AM, not empty or wrapped")
	})
}

func TestFindClosestStopByTimeWithDelays_NormalDay(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	// A regular summer day — no DST transition.
	serviceDate := time.Date(2024, 6, 15, 0, 0, 0, 0, la)

	stopTimes := []*gtfsdb.StopTime{
		makeStopTime("stop-8am", 28800),   // 8:00 AM = 28 800 s
		makeStopTime("stop-830am", 30600), // 8:30 AM = 30 600 s
		makeStopTime("stop-9am", 32400),   // 9:00 AM = 32 400 s
	}

	currentTime := time.Date(2024, 6, 15, 8, 31, 0, 0, la) // 8:31 AM
	closestID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
	assert.Equal(t, "stop-830am", closestID)
}

func TestFindClosestStopByTimeWithDelays_OvernightTrip(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	// Service date is Jun 15; trip runs past midnight into Jun 16.
	// GTFS encodes 1:00 AM next day as 25:00:00 = 90 000 s.
	serviceDate := time.Date(2024, 6, 15, 0, 0, 0, 0, la)

	stopTimes := []*gtfsdb.StopTime{
		makeStopTime("stop-midnight", 86400), // 24:00:00 = midnight next day
		makeStopTime("stop-1am-next", 90000), // 25:00:00 = 1:00 AM next day
	}

	currentTime := time.Date(2024, 6, 16, 1, 0, 0, 0, la) // 1:00 AM on Jun 16
	closestID, _ := findClosestStopByTimeWithDelays(currentTime, serviceDate, stopTimes, StopDelays{})
	assert.Equal(t, "stop-1am-next", closestID)
}

func TestInferOrientationFromShape(t *testing.T) {
	tests := []struct {
		name      string
		lat, lon  float64
		shape     []gtfs.ShapePoint
		wantMin   float64
		wantMax   float64
		wantExact *float64
	}{
		{
			name:      "fewer than 2 points returns -1",
			lat:       40.0,
			lon:       -122.0,
			shape:     []gtfs.ShapePoint{{Latitude: 40.0, Longitude: -122.0}},
			wantExact: floatPtr(-1),
		},
		{
			name: "east heading (~0 degrees)",
			lat:  40.0,
			lon:  0.5,
			shape: []gtfs.ShapePoint{
				{Latitude: 40.0, Longitude: 0.0},
				{Latitude: 40.0, Longitude: 1.0},
			},
			wantMin: 355.0,
			wantMax: 5.0, // wraps through 0
		},
		{
			name: "north heading (~90 degrees)",
			lat:  0.5,
			lon:  0.0,
			shape: []gtfs.ShapePoint{
				{Latitude: 0.0, Longitude: 0.0},
				{Latitude: 1.0, Longitude: 0.0},
			},
			wantMin: 85.0,
			wantMax: 95.0,
		},
		{
			name: "south heading (~270 degrees)",
			lat:  0.5,
			lon:  0.0,
			shape: []gtfs.ShapePoint{
				{Latitude: 1.0, Longitude: 0.0},
				{Latitude: 0.0, Longitude: 0.0},
			},
			wantMin: 265.0,
			wantMax: 275.0,
		},
		{
			name: "closest segment selection picks east segment over distant north segment",
			lat:  40.1,
			lon:  0.5,
			shape: []gtfs.ShapePoint{
				{Latitude: 40.0, Longitude: 0.0},
				{Latitude: 40.0, Longitude: 1.0}, // east segment, vehicle is nearby
				{Latitude: 80.0, Longitude: 0.0},
				{Latitude: 81.0, Longitude: 0.0}, // north segment, vehicle is far away
			},
			wantMin: 355.0,
			wantMax: 5.0, // east heading, wraps through 0
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := inferOrientationFromShape(tc.lat, tc.lon, tc.shape)
			if tc.wantExact != nil {
				assert.InDelta(t, *tc.wantExact, got, 0.001)
				return
			}
			// Handle ranges that wrap through 0 (e.g. east heading: 355..5)
			if tc.wantMin > tc.wantMax {
				assert.True(t, got >= tc.wantMin || got <= tc.wantMax,
					"expected orientation in [%.1f, 360) or [0, %.1f], got %.2f", tc.wantMin, tc.wantMax, got)
			} else {
				assert.InDelta(t, (tc.wantMin+tc.wantMax)/2, got, (tc.wantMax-tc.wantMin)/2+0.001,
					"expected orientation between %.1f and %.1f, got %.2f", tc.wantMin, tc.wantMax, got)
			}
		})
	}
}

func floatPtr(f float64) *float64 { return &f }

func TestGetNextAndPreviousTripIDs_SingleTripBlock(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	tripID := "trip_single_block"
	agencyID := "RABA"
	serviceDate := time.Date(2024, 6, 16, 0, 0, 0, 0, time.UTC)

	_, _ = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "RABA", Name: "RABA", Url: "a", Timezone: "utc"})
	_, _ = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "1", AgencyID: "RABA", Type: 3})
	_, _ = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "1", StartDate: "20240101", EndDate: "20241231"})

	_, err := queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        tripID,
		RouteID:   "1",
		ServiceID: "1",
		BlockID:   nulls.String("single_trip_block"),
	})
	require.NoError(t, err)

	trip, err := queries.GetTrip(ctx, tripID)
	require.NoError(t, err)

	indexID, err := queries.CreateBlockTripIndex(ctx, gtfsdb.CreateBlockTripIndexParams{
		IndexKey:        "idx_single",
		ServiceIds:      "1",
		StopSequenceKey: "stop1",
		CreatedAt:       time.Now().Unix(),
	})
	require.NoError(t, err)

	err = queries.CreateBlockTripEntry(ctx, gtfsdb.CreateBlockTripEntryParams{
		BlockTripIndexID:  indexID,
		TripID:            tripID,
		BlockID:           nulls.String("single_trip_block"),
		ServiceID:         "1",
		BlockTripSequence: 0,
	})
	require.NoError(t, err)

	next, prev, _, err := api.GetNextAndPreviousTripIDs(ctx, &trip, agencyID, serviceDate)
	require.NoError(t, err)
	assert.Empty(t, next)
	assert.Empty(t, prev)
}

func TestGetNextAndPreviousTripIDs_TripNotInBlockOnDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	tripID := "trip_not_in_block"
	agencyID := "RABA"
	serviceDate := time.Date(2024, 6, 16, 0, 0, 0, 0, time.UTC)

	_, _ = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "RABA", Name: "RABA", Url: "a", Timezone: "utc"})
	_, _ = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "1", AgencyID: "RABA", Type: 3})
	_, _ = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "1", StartDate: "20240101", EndDate: "20241231"})

	_, err := queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        tripID,
		RouteID:   "1",
		ServiceID: "1",
		BlockID:   nulls.String("missing_block"),
	})
	require.NoError(t, err)

	trip, err := queries.GetTrip(ctx, tripID)
	require.NoError(t, err)

	next, prev, _, err := api.GetNextAndPreviousTripIDs(ctx, &trip, agencyID, serviceDate)
	require.NoError(t, err)
	assert.Empty(t, next)
	assert.Empty(t, prev)
}

func TestGetNextAndPreviousTripIDs_BlocklessTripSharesID(t *testing.T) {
	tests := []struct {
		name    string
		blockID sql.NullString
	}{
		{
			name:    "empty_string_block_id",
			blockID: nulls.String(""),
		},
		{
			name:    "null_block_id",
			blockID: sql.NullString{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()
			ctx := context.Background()
			queries := api.GtfsManager.GtfsDB.Queries

			agencyID := "RABA"
			serviceDate := time.Date(2024, 6, 16, 0, 0, 0, 0, time.UTC)

			_, _ = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "RABA", Name: "RABA", Url: "a", Timezone: "utc"})
			_, _ = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "1", AgencyID: "RABA", Type: 3})
			_, _ = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
				ID:        "1",
				StartDate: "20240101",
				EndDate:   "20241231",
				Sunday:    1,
			})
			_, _ = queries.CreateStop(ctx, gtfsdb.CreateStopParams{ID: "stop1", Name: nulls.String("Stop 1")})
			_, _ = queries.CreateStop(ctx, gtfsdb.CreateStopParams{ID: "stop2", Name: nulls.String("Stop 2")})

			// Trip 1: blockless trip with ID "shared_block"
			_, err := queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
				ID:               "shared_block",
				RouteID:          "1",
				ServiceID:        "1",
				BlockID:          tt.blockID,
				MinArrivalTime:   nulls.Int64(1000),
				MaxDepartureTime: nulls.Int64(2000),
			})
			require.NoError(t, err)

			// Trip 2: blocked trip with BlockID "shared_block"
			_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
				ID:               "trip_blocked",
				RouteID:          "1",
				ServiceID:        "1",
				BlockID:          nulls.String("shared_block"),
				MinArrivalTime:   nulls.Int64(3000),
				MaxDepartureTime: nulls.Int64(4000),
			})
			require.NoError(t, err)

			_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
				TripID:        "shared_block",
				ArrivalTime:   1000,
				DepartureTime: 1000,
				StopID:        "stop1",
				StopSequence:  1,
			})
			require.NoError(t, err)

			_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
				TripID:        "trip_blocked",
				ArrivalTime:   3000,
				DepartureTime: 3000,
				StopID:        "stop2",
				StopSequence:  1,
			})
			require.NoError(t, err)

			trip1, err := queries.GetTrip(ctx, "shared_block")
			require.NoError(t, err)

			trip2, err := queries.GetTrip(ctx, "trip_blocked")
			require.NoError(t, err)

			// Test GetNextAndPreviousTripIDs for blockless trip
			next1, prev1, _, err := api.GetNextAndPreviousTripIDs(ctx, &trip1, agencyID, serviceDate)
			require.NoError(t, err)
			assert.Equal(t, utils.FormCombinedID(agencyID, "trip_blocked"), next1)
			assert.Empty(t, prev1)

			// Test GetNextAndPreviousTripIDs for blocked trip
			next2, prev2, _, err := api.GetNextAndPreviousTripIDs(ctx, &trip2, agencyID, serviceDate)
			require.NoError(t, err)
			assert.Empty(t, next2)
			assert.Equal(t, utils.FormCombinedID(agencyID, "shared_block"), prev2)

			// Test blockTripSequence
			seq1, ok1 := api.blockTripSequence(ctx, "shared_block", serviceDate)
			assert.True(t, ok1)
			assert.Equal(t, 0, seq1)

			seq2, ok2 := api.blockTripSequence(ctx, "trip_blocked", serviceDate)
			assert.True(t, ok2)
			assert.Equal(t, 1, seq2)

			// Test getFirstStopOfNextTripInBlock
			nextStop1 := api.getFirstStopOfNextTripInBlock(ctx, "shared_block")
			require.NotNil(t, nextStop1)
			assert.Equal(t, "stop2", nextStop1.StopID)
			assert.Equal(t, "trip_blocked", nextStop1.TripID)

			nextStop2 := api.getFirstStopOfNextTripInBlock(ctx, "trip_blocked")
			assert.Nil(t, nextStop2)
		})
	}
}

func makeTestTrip(id string, directionID sql.NullInt64) gtfsdb.Trip {
	return gtfsdb.Trip{ID: id, DirectionID: directionID}
}

func nullDir() sql.NullInt64    { return sql.NullInt64{Valid: false} }
func dir(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

func TestGroupTripsByDirection_TwoDirections(t *testing.T) {
	trips := []gtfsdb.Trip{
		makeTestTrip("t-inbound-2", dir(0)),
		makeTestTrip("t-inbound-1", dir(0)),
		makeTestTrip("t-outbound-1", dir(1)),
		makeTestTrip("t-outbound-2", dir(1)),
	}

	groups := groupTripsByDirection(trips)

	require.Len(t, groups, 2)

	assert.Equal(t, "0", groups[0].GroupID)
	assert.Equal(t, int64(0), groups[0].DirectionID.Int64)
	assert.True(t, groups[0].DirectionID.Valid)
	assert.Equal(t, []string{"t-inbound-1", "t-inbound-2"}, testTripIDs(groups[0].Trips))

	assert.Equal(t, "1", groups[1].GroupID)
	assert.Equal(t, int64(1), groups[1].DirectionID.Int64)
	assert.True(t, groups[1].DirectionID.Valid)
	assert.Equal(t, []string{"t-outbound-1", "t-outbound-2"}, testTripIDs(groups[1].Trips))
}

// TestGroupTripsByDirection_SingleDirection verifies single-direction routes produce one group "0".
func TestGroupTripsByDirection_SingleDirection(t *testing.T) {
	trips := []gtfsdb.Trip{
		makeTestTrip("t-b", dir(0)),
		makeTestTrip("t-a", dir(0)),
	}

	groups := groupTripsByDirection(trips)

	require.Len(t, groups, 1)
	assert.Equal(t, "0", groups[0].GroupID)
	assert.Equal(t, []string{"t-a", "t-b"}, testTripIDs(groups[0].Trips))
}

// TestGroupTripsByDirection_NullDirectionID verifies that NULL direction_id is surfaced
// via group.DirectionID.Valid == false so callers can fall back to single-trip stop ordering.
func TestGroupTripsByDirection_NullDirectionID(t *testing.T) {
	trips := []gtfsdb.Trip{
		makeTestTrip("t-2", nullDir()),
		makeTestTrip("t-1", nullDir()),
	}

	groups := groupTripsByDirection(trips)

	require.Len(t, groups, 1)
	assert.Equal(t, "", groups[0].GroupID)
	assert.False(t, groups[0].DirectionID.Valid, "NULL direction_id must be surfaced via Valid=false")
	assert.Equal(t, []string{"t-1", "t-2"}, testTripIDs(groups[0].Trips))
}

func TestGroupTripsByDirection_MixedNullAndValid(t *testing.T) {
	trips := []gtfsdb.Trip{
		makeTestTrip("t-out", dir(1)),
		makeTestTrip("t-in", dir(0)),
		makeTestTrip("b-null", nullDir()),
		makeTestTrip("a-null", nullDir()),
	}

	groups := groupTripsByDirection(trips)

	require.Len(t, groups, 3)

	assert.Equal(t, "0", groups[0].GroupID)
	assert.Equal(t, dir(0), groups[0].DirectionID)
	assert.Equal(t, []string{"t-in"}, testTripIDs(groups[0].Trips))

	assert.Equal(t, "1", groups[1].GroupID)
	assert.Equal(t, dir(1), groups[1].DirectionID)
	assert.Equal(t, []string{"t-out"}, testTripIDs(groups[1].Trips))

	assert.Equal(t, "", groups[2].GroupID)
	assert.False(t, groups[2].DirectionID.Valid)
	assert.Equal(t, []string{"a-null", "b-null"}, testTripIDs(groups[2].Trips))
}

// TestGroupTripsByDirection_TripsWithinGroupSortedByID verifies deterministic trip order.
func TestGroupTripsByDirection_TripsWithinGroupSortedByID(t *testing.T) {
	trips := []gtfsdb.Trip{
		makeTestTrip("zzz", dir(1)),
		makeTestTrip("aaa", dir(1)),
		makeTestTrip("mmm", dir(1)),
	}

	groups := groupTripsByDirection(trips)

	require.Len(t, groups, 1)
	assert.Equal(t, []string{"aaa", "mmm", "zzz"}, testTripIDs(groups[0].Trips))
}

// testTripIDs extracts trip IDs for assertion readability.
func testTripIDs(trips []gtfsdb.Trip) []string {
	ids := make([]string, len(trips))
	for i, t := range trips {
		ids[i] = t.ID
	}
	return ids
}

// TestFrequencyForEntry_FallbackQueryAndCaching verifies that a trip missing
// from freqMap is resolved with a per-trip query whose result is then cached,
// so repeat lookups hit the map instead of the database.
func TestFrequencyForEntry_FallbackQueryAndCaching(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	ctx := context.Background()
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	freqMap := make(map[string][]gtfsdb.Frequency)

	freq, err := api.frequencyForEntry(ctx, freqMap, freqTripID, serviceDate, serviceDate)
	require.NoError(t, err)
	require.NotNil(t, freq, "freq-trip has a frequency entry in the fixture")
	assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC), freq.StartTime.Time, "earliest start_time row is selected")
	assert.Equal(t, time.Duration(600)*time.Second, freq.Headway.Duration)

	require.Contains(t, freqMap, freqTripID, "fallback query result must be cached")

	cached, err := api.frequencyForEntry(ctx, freqMap, freqTripID, serviceDate, serviceDate)
	require.NoError(t, err)
	require.NotNil(t, cached)
	assert.Equal(t, freq, cached, "repeat lookup must reuse the cached row")
}

// TestFrequencyForEntry_NoFrequencyRowsCachedAsEmpty verifies that trips
// without any frequency entry are cached as empty so later lookups skip the
// per-trip query and still return a nil frequency.
func TestFrequencyForEntry_NoFrequencyRowsCachedAsEmpty(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	ctx := context.Background()
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	freqMap := make(map[string][]gtfsdb.Frequency)

	freq, err := api.frequencyForEntry(ctx, freqMap, freqNormalTripD, serviceDate, serviceDate)
	require.NoError(t, err)
	assert.Nil(t, freq, "trip without a frequency entry yields nil")

	require.Contains(t, freqMap, freqNormalTripD, "empty result must be cached as empty")
	assert.Empty(t, freqMap[freqNormalTripD])
}

// TestFrequencyForEntry_NilFreqMapSkipsCaching verifies that a nil freqMap
// falls back to the per-trip query without attempting to cache the result.
func TestFrequencyForEntry_NilFreqMapSkipsCaching(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	ctx := context.Background()
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	freq, err := api.frequencyForEntry(ctx, nil, freqTripID, serviceDate, serviceDate)
	require.NoError(t, err)
	require.NotNil(t, freq)
}

// TestFrequencyForEntry_DBErrorPropagates verifies that a failed per-trip
// query bubbles the error up instead of swallowing it.
func TestFrequencyForEntry_DBErrorPropagates(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	ctx := context.Background()
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	require.NoError(t, api.GtfsManager.GtfsDB.DB.Close(), "closing the fixture DB simulates a query failure")

	freqMap := make(map[string][]gtfsdb.Frequency)
	freq, err := api.frequencyForEntry(ctx, freqMap, freqTripID, serviceDate, serviceDate)
	require.Error(t, err, "a closed database must surface the query error")
	assert.Nil(t, freq)
	assert.NotContains(t, freqMap, freqTripID, "failed lookups must not be cached")
}

// TestSelectFrequency verifies window-based selection with fallback to the
// first row.
func TestSelectFrequency(t *testing.T) {
	freqs := []gtfsdb.Frequency{
		{TripID: "t", StartTime: int64(6 * time.Hour), EndTime: int64(9 * time.Hour), HeadwaySecs: 600},
		{TripID: "t", StartTime: int64(9 * time.Hour), EndTime: int64(12 * time.Hour), HeadwaySecs: 900},
	}
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	assert.Equal(t, &freqs[1], selectFrequency(freqs, serviceDate, serviceDate.Add(10*time.Hour)),
		"the window containing the effective time wins")
	assert.Equal(t, &freqs[0], selectFrequency(freqs, serviceDate, serviceDate.Add(12*time.Hour)),
		"end_time is exclusive; no match falls back to the first row")
	assert.Equal(t, &freqs[0], selectFrequency(freqs, serviceDate, serviceDate.Add(3*time.Hour)),
		"a time before all windows falls back to the first row")
}

func TestAbsorbSlack(t *testing.T) {
	clockSeconds := func(hour, minute int) int64 { return int64(hour*3600 + minute*60) }
	// Trip A dwells 2 minutes at seq 1, 5 minutes at seq 2 and none at
	// seq 3. Trip B starts after a 40-minute layover.
	snap := slackTestSnapshot(
		slackTestTrip{id: "A", stops: [][2]int64{
			{clockSeconds(8, 0), clockSeconds(8, 2)},
			{clockSeconds(8, 10), clockSeconds(8, 15)},
			{clockSeconds(8, 20), clockSeconds(8, 20)},
		}},
		slackTestTrip{id: "B", stops: [][2]int64{
			{clockSeconds(9, 0), clockSeconds(9, 0)},
		}},
	)

	tests := []struct {
		name                     string
		target                   scheduledStopKey
		blockScheduleSeconds     int64
		effectiveScheduleSeconds int64
		deviation                int
		wantArrivalDeviation     int
		wantDepartureDeviation   int
	}{
		{
			name:                     "early vehicle keeps its deviation",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 2},
			blockScheduleSeconds:     clockSeconds(7, 58),
			effectiveScheduleSeconds: clockSeconds(7, 58),
			deviation:                -60,
			wantArrivalDeviation:     -60,
			wantDepartureDeviation:   -60,
		},
		{
			name:                     "next stop past target keeps raw deviation",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 2},
			blockScheduleSeconds:     clockSeconds(8, 16),
			effectiveScheduleSeconds: clockSeconds(8, 16),
			deviation:                200,
			wantArrivalDeviation:     200,
			wantDepartureDeviation:   200,
		},
		{
			name:                     "unknown target keeps raw deviation",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 9},
			blockScheduleSeconds:     clockSeconds(7, 58),
			effectiveScheduleSeconds: clockSeconds(7, 58),
			deviation:                200,
			wantArrivalDeviation:     200,
			wantDepartureDeviation:   200,
		},
		{
			name:                     "dwell at intermediate stops is absorbed",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 3},
			blockScheduleSeconds:     clockSeconds(7, 58),
			effectiveScheduleSeconds: clockSeconds(7, 58),
			deviation:                500,
			wantArrivalDeviation:     80,
			wantDepartureDeviation:   80,
		},
		{
			name:                     "dwell already spent at next stop is not absorbed",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 2},
			blockScheduleSeconds:     clockSeconds(8, 11),
			effectiveScheduleSeconds: clockSeconds(8, 11),
			deviation:                300,
			wantArrivalDeviation:     300,
			wantDepartureDeviation:   60,
		},
		{
			name:                     "layover before a later trip is absorbed",
			target:                   scheduledStopKey{TripID: "B", StopSequenceInTrip: 1},
			blockScheduleSeconds:     clockSeconds(8, 16),
			effectiveScheduleSeconds: clockSeconds(8, 16),
			deviation:                174,
			wantArrivalDeviation:     0,
			wantDepartureDeviation:   0,
		},
		{
			// The block-level schedule time puts the vehicle past seq 1, so
			// only seq 2's dwell lies ahead of it.
			name:                     "next stop comes from the block-level deviation",
			target:                   scheduledStopKey{TripID: "A", StopSequenceInTrip: 3},
			blockScheduleSeconds:     clockSeconds(8, 3),
			effectiveScheduleSeconds: clockSeconds(7, 59),
			deviation:                500,
			wantArrivalDeviation:     200,
			wantDepartureDeviation:   200,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrivalDeviation, departureDeviation := absorbSlack(snap, slackPosition{
				target:                   tt.target,
				blockScheduleSeconds:     tt.blockScheduleSeconds,
				effectiveScheduleSeconds: tt.effectiveScheduleSeconds,
			}, tt.deviation)
			assert.Equal(t, tt.wantArrivalDeviation, arrivalDeviation)
			assert.Equal(t, tt.wantDepartureDeviation, departureDeviation)
		})
	}

	t.Run("no snapshot keeps raw deviation", func(t *testing.T) {
		arrivalDeviation, departureDeviation := absorbSlack(nil, slackPosition{}, 200)
		assert.Equal(t, 200, arrivalDeviation)
		assert.Equal(t, 200, departureDeviation)
	})
}

// slackTestTrip is one block trip for slackTestSnapshot: its ID and each
// stop's scheduled arrival and departure seconds, in stop sequence order
// starting at 1.
type slackTestTrip struct {
	id    string
	stops [][2]int64
}

// slackTestSnapshot builds a shapeless block snapshot with accumulated slack
// from trips in block order.
func slackTestSnapshot(trips ...slackTestTrip) *scheduledBlockSnapshot {
	snap := &scheduledBlockSnapshot{StopIndex: map[scheduledStopKey]int{}}
	blockTrips := make([]blockTripData, len(trips))
	for i, trip := range trips {
		blockTrips[i] = blockTripData{id: trip.id, stopTimes: make([]gtfsdb.GetBlockStopTimesWithDistanceForTripIDsRow, len(trip.stops))}
		for k, times := range trip.stops {
			snap.StopIndex[scheduledStopKey{TripID: trip.id, StopSequenceInTrip: k + 1}] = len(snap.Stops)
			snap.Stops = append(snap.Stops, blockStopMetric{
				TripID:             trip.id,
				StopSequenceInTrip: k + 1,
				BlockSequence:      len(snap.Stops),
				ArrivalSeconds:     times[0],
				DepartureSeconds:   times[1],
			})
		}
	}
	accumulateBlockSlack(snap.Stops, blockTrips, make([]float64, len(trips)))
	return snap
}

// blockStatusFiles is a block of two trips on one route: trip-08 runs A to B,
// then trip-09 runs B back to A.
func blockStatusFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"blk,Block Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r,blk,R,Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"A,Stop A,47.6000,-122.3000\n" +
			"B,Stop B,47.6100,-122.3000\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\n" +
			"r,svc,trip-08,block\n" +
			"r,svc,trip-09,block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"trip-08,10:00:00,10:00:00,A,1\n" +
			"trip-08,10:05:00,10:05:00,B,2\n" +
			"trip-09,10:10:00,10:10:00,B,1\n" +
			"trip-09,10:15:00,10:15:00,A,2\n",
	}
}

// With only the schedule, Java reads closest and next stops off the block's
// scheduled location, so a later trip in the block reports where the active
// trip is rather than its own first stop.
func TestBuildTripStatus_LaterBlockTripUsesBlockStops(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2025, 1, 1, 10, 4, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(currentTime), "block-status.zip", blockStatusFiles())

	status, _, err := api.BuildTripStatus(context.Background(), "blk", "trip-09", nil, serviceDate, currentTime, nil)
	require.NoError(t, err)

	assert.Equal(t, "blk_B", status.NextStop)
	assert.Equal(t, 60, status.NextStopTimeOffset)
	assert.Equal(t, "blk_B", status.ClosestStop)
	assert.Equal(t, 60, status.ClosestStopTimeOffset)
}

// The next trip starts 0.04 degrees of latitude, 4448m, past the end of the
// first, and Java counts that gap in the distance along the block.
func TestArrivals_BlockDistanceCountsGapBetweenTrips(t *testing.T) {
	files := blockStatusFiles()
	files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\n" +
		"A,Stop A,47.6000,-122.3000\n" +
		"B,Stop B,47.6100,-122.3000\n" +
		"C,Stop C,47.6500,-122.3000\n" +
		"D,Stop D,47.6600,-122.3000\n"
	files["shapes.txt"] = "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
		"A-B,47.6000,-122.3000,1\n" +
		"A-B,47.6100,-122.3000,2\n" +
		"C-D,47.6500,-122.3000,1\n" +
		"C-D,47.6600,-122.3000,2\n"
	files["trips.txt"] = "route_id,service_id,trip_id,block_id,shape_id\n" +
		"r,svc,trip-08,block,A-B\n" +
		"r,svc,trip-09,block,C-D\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"trip-08,10:00:00,10:00:00,A,1\n" +
		"trip-08,10:04:00,10:04:00,B,2\n" +
		"trip-09,10:14:00,10:14:00,C,1\n" +
		"trip-09,10:18:00,10:18:00,D,2\n"

	tests := []struct {
		name             string
		now              time.Time
		wantActiveTrip   string
		wantDistanceFrom float64
	}{
		{"halfway along the first trip", time.Date(2025, 1, 1, 10, 2, 0, 0, time.UTC), "blk_trip-08", 556 + 4448 + 1112},
		{"halfway through the layover", time.Date(2025, 1, 1, 10, 9, 0, 0, time.UTC), "blk_trip-08", 2224 + 1112},
		{"start of the next trip", time.Date(2025, 1, 1, 10, 14, 0, 0, time.UTC), "blk_trip-09", 1112},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.now), "block-gap.zip", files)

			_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
				"/api/where/arrivals-and-departures-for-stop/blk_D.json?key=TEST")

			arrivals := model.Data.Entry.ArrivalsAndDepartures
			require.Len(t, arrivals, 1)
			require.NotNil(t, arrivals[0].TripStatus)
			assert.Equal(t, tt.wantActiveTrip, arrivals[0].TripStatus.ActiveTripID)
			assert.InDelta(t, tt.wantDistanceFrom, arrivals[0].DistanceFromStop, 2)
		})
	}
}

// A trip update without a vehicle position still places the trip on its
// block: Java shifts the block's scheduled location by the update's one
// schedule deviation and reads closest and next stops from it, rather than
// applying per-stop delays to the trip's own stops.
func TestBuildTripStatus_TripUpdateWithoutVehicleUsesShiftedBlockStops(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2025, 1, 1, 10, 4, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(currentTime), "block-status.zip", blockStatusFiles())
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	delay := 2 * time.Minute
	recordTime := currentTime.Add(-time.Minute)
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID:        gtfs.TripID{ID: "trip-09"},
		Timestamp: &recordTime,
		Delay:     &delay,
	})

	status, _, err := api.BuildTripStatus(context.Background(), "blk", "trip-09", nil, serviceDate, currentTime, nil)
	require.NoError(t, err)

	assert.Equal(t, 120, status.ScheduleDeviation)
	assert.Equal(t, "blk_A", status.ClosestStop, "the 10:03 record shifted to 10:01 is nearer trip-08's A than its B")
	assert.Equal(t, -60, status.ClosestStopTimeOffset)
	assert.Equal(t, "blk_B", status.NextStop)
	assert.Equal(t, 240, status.NextStopTimeOffset)
}

// An ADDED or DUPLICATED trip leaves the static block schedule, so with no
// vehicle position it keeps its own stops instead of reading another trip's
// stops off the block.
func TestBuildTripStatus_DynamicTripWithoutPositionKeepsOwnStops(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := time.Date(2025, 1, 1, 10, 4, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(currentTime), "block-status.zip", blockStatusFiles())

	for _, relationship := range []gtfsrt.TripDescriptor_ScheduleRelationship{
		gtfsrt.TripDescriptor_ADDED,
		gtfsrt.TripDescriptor_DUPLICATED,
	} {
		t.Run(relationship.String(), func(t *testing.T) {
			vehicle := &gtfs.Vehicle{
				ID:   &gtfs.VehicleID{ID: "bus-1"},
				Trip: &gtfs.Trip{ID: gtfs.TripID{ID: "trip-09", ScheduleRelationship: relationship}},
			}

			status, _, err := api.BuildTripStatus(context.Background(), "blk", "trip-09", vehicle, serviceDate, currentTime, nil)
			require.NoError(t, err)

			assert.Equal(t, "blk_B", status.NextStop)
			assert.Equal(t, 360, status.NextStopTimeOffset, "trip-09's own B at 10:10, not trip-08's B at 10:05")
		})
	}
}

// segmentOrientation measures the angle counter-clockwise from east on raw
// latitude and longitude degrees, as Java's SphericalGeometryLibrary.
// getOrientation does, with no correction for latitude.
func TestSegmentOrientation_MatchesJava(t *testing.T) {
	from := gtfs.ShapePoint{Latitude: 47.6, Longitude: -122.33}
	tests := []struct {
		name string
		to   gtfs.ShapePoint
		want float64
	}{
		{"north-east diagonal", gtfs.ShapePoint{Latitude: 47.61, Longitude: -122.32}, 45},
		{"north", gtfs.ShapePoint{Latitude: 47.61, Longitude: -122.33}, 90},
		{"west", gtfs.ShapePoint{Latitude: 47.6, Longitude: -122.34}, 180},
		{"south-east diagonal", gtfs.ShapePoint{Latitude: 47.59, Longitude: -122.32}, 315},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, segmentOrientation(from, tt.to), 1e-6)
		})
	}
}

// Java's distanceAlongTrip comes from the location its record fixes, not from
// GPS, and its lastUpdateTime is the record's time rather than the position's.
func TestBuildTripStatus_VehicleWithRecordUsesScheduleDistance(t *testing.T) {
	serviceDate := time.Date(2025, 6, 2, 0, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(serviceDate)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	agencyID := mustGetAgencies(t, api)[0].ID
	trips, err := api.GtfsManager.GetTrips(ctx, 100)
	require.NoError(t, err)

	var tripID, routeID string
	var stopTimes []gtfsdb.StopTime
	var shapeRows []gtfsdb.GetShapePointsByTripIDRow
	for _, trip := range trips {
		shapeRows, err = api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(ctx, trip.ID)
		require.NoError(t, err)
		stopTimes, err = api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
		require.NoError(t, err)
		if len(shapeRows) > 1 && len(stopTimes) >= 3 {
			tripID, routeID = trip.ID, trip.RouteID
			break
		}
	}
	require.NotEmpty(t, tripID, "need a trip with shape data and stop times")

	midStop := stopTimes[len(stopTimes)/2]
	recordTime := serviceDate.Add(time.Duration(midStop.ArrivalTime))
	positionTime := recordTime.Add(20 * time.Second)
	mockClock.Set(positionTime)

	lastShapePoint := shapeRows[len(shapeRows)-1]
	latitude, longitude := float32(lastShapePoint.Lat), float32(lastShapePoint.Lon)
	tests := []struct {
		name        string
		vehicle     *gtfs.Vehicle
		positionAge time.Duration
	}{
		{name: "named update", vehicle: &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "bus"}}},
		{name: "anonymous update"},
		{name: "fresh named record with stale GPS", vehicle: &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "bus"}}, positionAge: 16 * time.Minute},
		{name: "fresh anonymous record with stale GPS", positionAge: 16 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			gpsTime := positionTime.Add(-tt.positionAge)
			api.GtfsManager.MockAddVehicleWithOptions("bus", tripID, routeID, internalgtfs.MockVehicleOptions{
				Position:  &gtfs.Position{Latitude: &latitude, Longitude: &longitude},
				Timestamp: &gpsTime,
			})
			onTime := time.Duration(0)
			api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
				ID:        gtfs.TripID{ID: tripID},
				Timestamp: &recordTime,
				Delay:     &onTime,
				Vehicle:   tt.vehicle,
			})

			status, _, err := api.BuildTripStatus(ctx, agencyID, tripID, nil, serviceDate, positionTime, nil)

			require.NoError(t, err)
			assert.Positive(t, status.ScheduledDistanceAlongTrip)
			assert.Equal(t, status.ScheduledDistanceAlongTrip, status.DistanceAlongTrip)
			assert.Zero(t, status.LastKnownDistanceAlongTrip)
			assert.Equal(t, recordTime.UnixMilli(), status.LastUpdateTime.UnixMilli())
			assert.Equal(t, "SCHEDULED", status.Status)
			assert.Equal(t, "in_progress", status.Phase)
			assert.True(t, status.Predicted)
			if tt.positionAge > 0 {
				assert.True(t, status.LastLocationUpdateTime.IsZero())
				assert.Nil(t, status.LastKnownLocation, "a fresh record must not revive stale GPS")
				assert.NotZero(t, status.Position.Lat, "use the record's scheduled position")
			} else {
				assert.Equal(t, positionTime.UnixMilli(), status.LastLocationUpdateTime.UnixMilli())
			}
		})
	}
}

// A shapeless trip takes the block's scheduled position, between stops, when
// it has no live vehicle. A vehicle whose GPS is older than the stale window
// counts as no vehicle, as Java drops its record, so it gets the same position.
func TestBuildTripStatus_ShapelessTripScheduledPosition(t *testing.T) {
	now := time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	staleGPSTime := now.Add(-20 * time.Minute)
	gpsLat, gpsLon := float32(37.80), float32(-122.40)

	tests := []struct {
		name       string
		addVehicle bool
	}{
		{name: "without a vehicle"},
		{name: "with a stale vehicle", addVehicle: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "agency-prefix.zip", agencyPrefixFiles())
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			if tt.addVehicle {
				api.GtfsManager.MockAddVehicleWithOptions("bus", "other-trip", "other-route", internalgtfs.MockVehicleOptions{
					Position:  &gtfs.Position{Latitude: &gpsLat, Longitude: &gpsLon},
					Timestamp: &staleGPSTime,
				})
			}

			status, _, err := api.BuildTripStatus(context.Background(), "other", "other-trip", nil, serviceDate, now, nil)
			require.NoError(t, err)

			// A third of the way from stop-1 (37.7749,-122.4194) to stop-2 (37.7849,-122.4094).
			assert.InDelta(t, 37.7749+0.01/3, status.Position.Lat, 1e-6)
			assert.InDelta(t, -122.4194+0.01/3, status.Position.Lon, 1e-6)
		})
	}
}

// totalDistanceAlongTrip is the active trip's length. When that trip has no
// shape it is the stop-to-stop distance, even if the requested trip has one.
func TestBuildTripStatus_ShapelessTripTotalDistance(t *testing.T) {
	now := time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	files := agencyPrefixFiles()
	files["shapes.txt"] += "detour,37.7749,-122.4194,1\n" +
		"detour,37.8049,-122.4194,2\n" +
		"detour,37.7849,-122.4094,3\n"
	files["trips.txt"] += "other-route,svc,shaped-trip,other-block,detour\n"
	files["stop_times.txt"] += "shaped-trip,09:00:00,09:00:00,stop-1,1\n" +
		"shaped-trip,09:30:00,09:30:00,stop-2,2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "shapeless.zip", files)

	tests := []struct {
		name   string
		tripID string
	}{
		{name: "active trip requested", tripID: "other-trip"},
		{name: "shaped block-mate requested", tripID: "shaped-trip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, _, err := api.BuildTripStatus(context.Background(), "other", tt.tripID, nil, serviceDate, now, nil)
			require.NoError(t, err)

			require.Equal(t, "other_other-trip", status.ActiveTripID)
			assert.InDelta(t, utils.Distance(37.7749, -122.4194, 37.7849, -122.4094), status.TotalDistanceAlongTrip, 0.01)
		})
	}
}

// A schedule reads its distances from the import, so a trip without a shape
// must have them measured stop to stop there too.
func TestBuildTripSchedule_ShapelessTripDistances(t *testing.T) {
	now := time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "shapeless.zip", agencyPrefixFiles())
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(t.Context(), "other-trip")
	require.NoError(t, err)

	schedule, err := api.BuildTripSchedule(t.Context(), "other", serviceDate, &trip, time.UTC, now)

	require.NoError(t, err)
	require.Len(t, schedule.StopTimes, 2)
	assert.Zero(t, schedule.StopTimes[0].DistanceAlongTrip)
	assert.InDelta(t, utils.Distance(37.7749, -122.4194, 37.7849, -122.4094), schedule.StopTimes[1].DistanceAlongTrip, 0.01)
}

// TestBuildTripStatus_ShapelessTripCrossesAntimeridian verifies that a
// scheduled position stays near the two stops when their longitudes wrap.
func TestBuildTripStatus_ShapelessTripCrossesAntimeridian(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	departure := serviceDate.Add(10 * time.Hour)
	tests := []struct {
		name               string
		fromLon, toLon     float64
		wantBeforeCrossing float64
		wantAfterCrossing  float64
		wantOrientation    float64
	}{
		{"eastbound", 179.95, -179.95, 179.983333333, -179.983333333, 0},
		{"westbound", -179.95, 179.95, -179.983333333, 179.983333333, 180},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := agencyPrefixFiles()
			files["stops.txt"] = fmt.Sprintf("stop_id,stop_name,stop_lat,stop_lon\n"+
				"stop-1,Stop One,-16.8,%.2f\nstop-2,Stop Two,-16.8,%.2f\n", tt.fromLon, tt.toLon)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(departure), "antimeridian.zip", files)

			for _, sample := range []struct {
				elapsed time.Duration
				wantLon float64
			}{
				{10 * time.Minute, tt.wantBeforeCrossing},
				{20 * time.Minute, tt.wantAfterCrossing},
			} {
				t.Run(sample.elapsed.String(), func(t *testing.T) {
					now := departure.Add(sample.elapsed)
					status, _, err := api.BuildTripStatus(context.Background(), "other", "other-trip", nil, serviceDate, now, nil)
					require.NoError(t, err)
					assert.InDelta(t, -16.8, status.Position.Lat, 1e-5)
					assert.InDelta(t, sample.wantLon, status.Position.Lon, 1e-5)
					assert.InDelta(t, tt.wantOrientation, status.Orientation, 1e-5)
				})
			}
		})
	}
}

func TestInferOrientationFromShapeDuplicatePoints(t *testing.T) {
	tests := []struct {
		name     string
		lat, lon float64
		shape    []gtfsdb.GetShapePointsByTripIDRow
		expected float64
	}{
		{
			name: "Duplicates and non duplicates",
			lat:  40.0,
			lon:  -122.0,
			shape: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 40.0, Lon: -122.0},
				{Lat: 40.0, Lon: -122.0},
				{Lat: 41.0, Lon: -122.0},
			},
			expected: 90.0,
		},
		{
			name: "Duplicates only",
			lat:  40.0,
			lon:  -122.0,
			shape: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 40.0, Lon: -122.0},
				{Lat: 40.0, Lon: -122.0},
			},
			expected: -1,
		},
		{
			name: "Single point",
			lat:  40.0,
			lon:  -122.0,
			shape: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 40.0, Lon: -122.0},
			},
			expected: -1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := inferOrientationFromShape(tc.lat, tc.lon, shapeRowsToPoints(tc.shape))
			assert.InDelta(t, tc.expected, got, 1e-6)
		})
	}
}
