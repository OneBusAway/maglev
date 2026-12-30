package restapi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/servicedate"
)

func TestGetVehicleStatusAndPhase_NilVehicle(t *testing.T) {
	status, phase := GetVehicleStatusAndPhase(nil)
	assert.Equal(t, "default", status)
	assert.Equal(t, "scheduled", phase)
}

func TestGetVehicleStatusAndPhase_ScheduledTrip(t *testing.T) {
	sr := gtfsrt.TripDescriptor_SCHEDULED
	vehicle := &gtfs.Vehicle{
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ScheduleRelationship: sr},
		},
	}
	status, phase := GetVehicleStatusAndPhase(vehicle)
	assert.Equal(t, "SCHEDULED", status)
	assert.Equal(t, "in_progress", phase)
}

func TestGetVehicleStatusAndPhase_CanceledTrip(t *testing.T) {
	sr := gtfsrt.TripDescriptor_CANCELED
	vehicle := &gtfs.Vehicle{
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ScheduleRelationship: sr},
		},
	}
	status, phase := GetVehicleStatusAndPhase(vehicle)
	assert.Equal(t, "CANCELED", status)
	assert.Equal(t, "", phase, "canceled trip should have empty phase")
}

func TestGetVehicleStatusAndPhase_AddedTrip(t *testing.T) {
	sr := gtfsrt.TripDescriptor_ADDED
	vehicle := &gtfs.Vehicle{
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ScheduleRelationship: sr},
		},
	}
	status, phase := GetVehicleStatusAndPhase(vehicle)
	assert.Equal(t, "ADDED", status)
	assert.Equal(t, "in_progress", phase)
}

func TestGetVehicleStatusAndPhase_DuplicatedTrip(t *testing.T) {
	sr := gtfsrt.TripDescriptor_DUPLICATED
	vehicle := &gtfs.Vehicle{
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ScheduleRelationship: sr},
		},
	}
	status, phase := GetVehicleStatusAndPhase(vehicle)
	assert.Equal(t, "DUPLICATED", status)
	assert.Equal(t, "in_progress", phase)
}

func TestGetVehicleStatusAndPhase_NoTripInfo(t *testing.T) {
	// Vehicle present but no Trip field — should default to SCHEDULED
	vehicle := &gtfs.Vehicle{}
	status, phase := GetVehicleStatusAndPhase(vehicle)
	assert.Equal(t, "SCHEDULED", status)
	assert.Equal(t, "in_progress", phase)
}

func TestStaleDetector_NilVehicle(t *testing.T) {
	d := NewStaleDetector()
	assert.True(t, d.Check(nil, time.Now()), "nil vehicle should be considered stale")
}

func TestStaleDetector_NilTimestamp_NoPosition(t *testing.T) {
	d := NewStaleDetector()
	vehicle := &gtfs.Vehicle{}
	assert.True(t, d.Check(vehicle, time.Now()), "vehicle with nil timestamp and no position should be considered stale")
}

func TestStaleDetector_NilTimestamp_WithPosition(t *testing.T) {
	d := NewStaleDetector()
	lat := float32(37.7749)
	lon := float32(-122.4194)
	vehicle := &gtfs.Vehicle{
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
	}
	assert.False(t, d.Check(vehicle, time.Now()), "vehicle with nil timestamp but valid position should not be stale")
}

func TestStaleDetector_FreshVehicle(t *testing.T) {
	d := NewStaleDetector()
	now := time.Now()
	recent := now.Add(-5 * time.Minute)
	vehicle := &gtfs.Vehicle{Timestamp: &recent}
	assert.False(t, d.Check(vehicle, now), "vehicle updated 5 minutes ago should not be stale with 15-minute threshold")
}

func TestStaleDetector_StaleVehicle(t *testing.T) {
	d := NewStaleDetector()
	now := time.Now()
	old := now.Add(-20 * time.Minute)
	vehicle := &gtfs.Vehicle{Timestamp: &old}
	assert.True(t, d.Check(vehicle, now), "vehicle updated 20 minutes ago should be stale with 15-minute threshold")
}

func TestStaleDetector_ExactThreshold(t *testing.T) {
	d := NewStaleDetector()
	now := time.Now()
	exactly := now.Add(-15 * time.Minute)
	vehicle := &gtfs.Vehicle{Timestamp: &exactly}
	// Exactly at threshold is NOT stale (threshold is strict >)
	assert.False(t, d.Check(vehicle, now), "vehicle at exactly 15 minutes should not be stale")
}

func TestStaleDetector_VehicleTimestampAfterCurrentTime(t *testing.T) {
	d := NewStaleDetector()
	now := time.Now()
	future := now.Add(20 * time.Minute)
	vehicle := &gtfs.Vehicle{Timestamp: &future}
	assert.True(t, d.Check(vehicle, now), "vehicle timestamp 20 minutes after currentTime should be stale")
}

func TestStaleDetector_VehicleTimestampSlightlyAfterCurrentTime(t *testing.T) {
	d := NewStaleDetector()
	now := time.Now()
	future := now.Add(5 * time.Minute)
	vehicle := &gtfs.Vehicle{Timestamp: &future}
	assert.False(t, d.Check(vehicle, now), "vehicle timestamp 5 minutes after currentTime should not be stale")
}

func TestBuildVehicleStatus_NilVehicleSetsDefaultStatus(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	now := time.Now()
	status := models.NewTripStatus()
	api.BuildVehicleStatus(ctx, nil, "any-trip", "any-agency", status, now)

	assert.Equal(t, "default", status.Status)
	assert.Equal(t, "scheduled", status.Phase)
	assert.False(t, status.Predicted, "BuildVehicleStatus must not set Predicted")
}

func TestBuildVehicleStatus_StaleVehicleSetsDefaultStatus(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	now := time.Now()
	old := now.Add(-20 * time.Minute)
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Timestamp: &old,
	}

	status := models.NewTripStatus()
	api.BuildVehicleStatus(ctx, vehicle, "any-trip", "any-agency", status, now)

	assert.Equal(t, "default", status.Status)
	assert.Equal(t, "scheduled", status.Phase)
}

func TestBuildVehicleStatus_FreshVehicleWithPosition_SetsLocationAndPhase(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	now := time.Now()
	lat := float32(37.7749)
	lon := float32(-122.4194)
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Timestamp: &now,
		Position: &gtfs.Position{
			Latitude:  &lat,
			Longitude: &lon,
		},
	}

	status := models.NewTripStatus()
	api.BuildVehicleStatus(ctx, vehicle, "any-trip", "any-agency", status, now)

	assert.False(t, status.Predicted, "BuildVehicleStatus must not set Predicted")
	assert.Equal(t, "SCHEDULED", status.Status)
	assert.Equal(t, "in_progress", status.Phase)
}

func TestBuildVehicleStatus_FreshVehicleNoPosition_DoesNotSetPredicted(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	now := time.Now()
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Timestamp: &now,
		// No Position
	}

	status := models.NewTripStatus()
	api.BuildVehicleStatus(ctx, vehicle, "any-trip", "any-agency", status, now)

	assert.False(t, status.Predicted, "BuildVehicleStatus must not set Predicted")
}

func TestBuildVehicleStatus_BearingConversion(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tests := []struct {
		name                string
		bearing             float32
		expectedOrientation float64
	}{
		{
			name:                "North (0°) → 90°",
			bearing:             0,
			expectedOrientation: 90,
		},
		{
			name:                "East (90°) → 0°",
			bearing:             90,
			expectedOrientation: 0,
		},
		{
			name:                "South (180°) → 270°",
			bearing:             180,
			expectedOrientation: 270,
		},
		{
			name:                "West (270°) → 180°",
			bearing:             270,
			expectedOrientation: 180,
		},
		{
			name:                "NW (315°) → 135°",
			bearing:             315,
			expectedOrientation: 135,
		},
		{
			name:                "Bearing > 90 wraps (120°) → 330°",
			bearing:             120,
			expectedOrientation: 330,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			lat := float32(37.7749)
			lon := float32(-122.4194)
			bearing := tt.bearing
			vehicle := &gtfs.Vehicle{
				ID:        &gtfs.VehicleID{ID: "v-bearing"},
				Timestamp: &now,
				Position: &gtfs.Position{
					Latitude:  &lat,
					Longitude: &lon,
					Bearing:   &bearing,
				},
			}

			status := models.NewTripStatus()
			api.BuildVehicleStatus(ctx, vehicle, "any-trip", "any-agency", status, now)

			assert.Equal(t, tt.expectedOrientation, status.Orientation, "Orientation should be (90 - bearing) with wraparound")
			assert.Equal(t, tt.expectedOrientation, status.LastKnownOrientation, "LastKnownOrientation should match Orientation")
		})
	}
}

func TestResolveActiveTripID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	// Monday within the RABA dataset's active service period.
	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, time.UTC)
	formattedDate := serviceDate.Format("20060102")
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, formattedDate)
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs)

	trips, err := api.GtfsManager.GetTrips(ctx, 200)
	require.NoError(t, err)

	// Find a block with at least two ordered trips that have scheduled windows.
	var blockTrips []gtfsdb.GetTripsByBlockIDOrderedRow
	seen := make(map[string]bool)
	for _, tr := range trips {
		row, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, tr.ID)
		if err != nil || !row.BlockID.Valid || row.BlockID.String == "" || seen[row.BlockID.String] {
			continue
		}
		seen[row.BlockID.String] = true

		ordered, err := api.GtfsManager.GtfsDB.Queries.GetTripsByBlockIDOrdered(ctx, gtfsdb.GetTripsByBlockIDOrderedParams{
			BlockID:    nulls.String(row.BlockID.String),
			AgencyID:   testdata.Raba.ID,
			ServiceIds: serviceIDs,
		})
		if err != nil {
			continue
		}
		var withWindows []gtfsdb.GetTripsByBlockIDOrderedRow
		for _, bt := range ordered {
			if bt.EarliestTime.Valid && bt.LatestTime.Valid {
				withWindows = append(withWindows, bt)
			}
		}
		if len(withWindows) >= 2 {
			blockTrips = withWindows
			break
		}
	}
	require.GreaterOrEqual(t, len(blockTrips), 2, "need a block with >=2 scheduled trips in test data")

	nominal := blockTrips[0]
	active := blockTrips[1]

	t.Run("returns interlining active trip at its scheduled time", func(t *testing.T) {
		// A reference time inside the second trip's window while the nominal trip is the first.
		midWindowNs := (active.EarliestTime.Int64 + active.LatestTime.Int64) / 2
		refTime := serviceDate.Add(time.Duration(midWindowNs))

		got, gotDate := api.resolveActiveTripID(ctx, nominal.ID, refTime)
		assert.Equal(t, active.ID, got,
			"expected the trip whose scheduled window contains the reference time")
		assert.Equal(t, servicedate.Of(serviceDate), gotDate,
			"a same-day match keeps the reference date, got %v", gotDate)
	})

	t.Run("returns nominal trip within its own window", func(t *testing.T) {
		midWindowNs := (nominal.EarliestTime.Int64 + nominal.LatestTime.Int64) / 2
		refTime := serviceDate.Add(time.Duration(midWindowNs))

		got, _ := api.resolveActiveTripID(ctx, nominal.ID, refTime)
		assert.Equal(t, nominal.ID, got)
	})

	t.Run("falls back to nominal when no window matches", func(t *testing.T) {
		// A time before any block trip starts.
		refTime := serviceDate.Add(-1 * time.Hour)
		got, _ := api.resolveActiveTripID(ctx, nominal.ID, refTime)
		assert.Equal(t, nominal.ID, got)
	})

	t.Run("falls back to nominal for unknown trip", func(t *testing.T) {
		got, _ := api.resolveActiveTripID(ctx, "nonexistent-trip", serviceDate)
		assert.Equal(t, "nonexistent-trip", got)
	})

	t.Run("resolves active trip when blockless nominal trip shares ID with block", func(t *testing.T) {
		serviceID := serviceIDs[0]
		nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, blockTrips[0].ID)
		require.NoError(t, err)
		routeID := nominalRow.RouteID

		sharedBlockID := "blockless-shared-block-id"

		// Nominal trip is blockless with ID matching the block ID.
		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               sharedBlockID,
			RouteID:          routeID,
			ServiceID:        serviceID,
			BlockID:          nulls.String(""),
			MinArrivalTime:   nulls.Int64(10 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(10*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		// Active trip has explicit block_id pointing to the shared block ID.
		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               "trip-in-shared-block",
			RouteID:          routeID,
			ServiceID:        serviceID,
			BlockID:          nulls.String(sharedBlockID),
			MinArrivalTime:   nulls.Int64(11 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(11*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		// Reference time inside the active trip's window (11:15).
		refTime := serviceDate.Add(11*time.Hour + 15*time.Minute)
		got, gotDate := api.resolveActiveTripID(ctx, sharedBlockID, refTime)
		assert.Equal(t, "trip-in-shared-block", got,
			"a vehicle reporting a blockless trip must resolve to the active trip in its shared block")
		assert.Equal(t, servicedate.Of(serviceDate), gotDate)
	})

	t.Run("lone blockless trip resolves to itself", func(t *testing.T) {
		serviceID := serviceIDs[0]
		nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, blockTrips[0].ID)
		require.NoError(t, err)
		routeID := nominalRow.RouteID

		loneTripID := "lone-blockless-trip"
		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               loneTripID,
			RouteID:          routeID,
			ServiceID:        serviceID,
			BlockID:          nulls.String(""),
			MinArrivalTime:   nulls.Int64(14 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(14*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		// Reference time outside its window when no other trip exists in the block.
		refTime := serviceDate.Add(15 * time.Hour)
		got, gotDate := api.resolveActiveTripID(ctx, loneTripID, refTime)
		assert.Equal(t, loneTripID, got,
			"a lone blockless trip must resolve to itself")
		assert.Equal(t, servicedate.Of(serviceDate), gotDate)
	})

	t.Run("resolves a past-midnight trip on the following calendar day", func(t *testing.T) {
		// Build a synthetic block on an existing active service. The second trip's
		// window runs past 24:00 (25:00-25:30), i.e. 01:00-01:30 the next calendar day.
		serviceID := serviceIDs[0]
		nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, blockTrips[0].ID)
		require.NoError(t, err)
		routeID := nominalRow.RouteID

		blockID := nulls.String("rollover-block")
		const dayNs = int64(24 * time.Hour)

		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               "rollover-nominal",
			RouteID:          routeID,
			ServiceID:        serviceID,
			BlockID:          blockID,
			MinArrivalTime:   nulls.Int64(23 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(23*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               "rollover-past-midnight",
			RouteID:          routeID,
			ServiceID:        serviceID,
			BlockID:          blockID,
			MinArrivalTime:   nulls.Int64(dayNs + int64(time.Hour)),                // 25:00
			MaxDepartureTime: nulls.Int64(dayNs + int64(time.Hour+30*time.Minute)), // 25:30
		})
		require.NoError(t, err)

		// 01:15 on the day after the service date falls inside the 25:00-25:30 window
		// of the previous service day.
		refTime := serviceDate.AddDate(0, 0, 1).Add(75 * time.Minute)
		got, gotDate := api.resolveActiveTripID(ctx, "rollover-nominal", refTime)
		assert.Equal(t, "rollover-past-midnight", got,
			"a trip whose window exceeds 24:00 must match a reference time on the next calendar day")
		assert.Equal(t, servicedate.Of(serviceDate), gotDate,
			"the matched trip runs on the previous service day, got %v", gotDate)
	})

	t.Run("matches wall-clock window across a DST transition", func(t *testing.T) {
		// 2024-11-03 is a fall-back DST day in America/Los_Angeles and has an active
		// RABA service. After the 02:00->01:00 shift, wall-clock 10:15 is 11h15m of
		// elapsed physical time since midnight, so elapsed-time math would miss a
		// 10:00-10:30 wall-clock window; wall-clock math matches it.
		loc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)
		dstDate := time.Date(2024, 11, 3, 0, 0, 0, 0, loc)
		dstServiceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, dstDate.Format("20060102"))
		require.NoError(t, err)
		require.NotEmpty(t, dstServiceIDs, "need an active RABA service on the DST date")

		nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, blockTrips[0].ID)
		require.NoError(t, err)

		blockID := nulls.String("dst-block")
		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               "dst-nominal",
			RouteID:          nominalRow.RouteID,
			ServiceID:        dstServiceIDs[0],
			BlockID:          blockID,
			MinArrivalTime:   nulls.Int64(8 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(8*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:               "dst-active",
			RouteID:          nominalRow.RouteID,
			ServiceID:        dstServiceIDs[0],
			BlockID:          blockID,
			MinArrivalTime:   nulls.Int64(10 * int64(time.Hour)),
			MaxDepartureTime: nulls.Int64(10*int64(time.Hour) + int64(30*time.Minute)),
		})
		require.NoError(t, err)

		refTime := time.Date(2024, 11, 3, 10, 15, 0, 0, loc)
		got, _ := api.resolveActiveTripID(ctx, "dst-nominal", refTime)
		assert.Equal(t, "dst-active", got,
			"GTFS windows are wall-clock and must match across a DST transition")
	})
}

// TestResolveActiveTripID_OffsetsFromServiceDayStart checks that block trips are
// matched from noon less twelve hours on days when the clocks change.
func TestResolveActiveTripID_OffsetsFromServiceDayStart(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	routes, err := queries.ListRoutes(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, routes)

	const hour = int64(time.Hour)
	for i, tc := range []struct {
		name       string
		timezone   string
		now        [5]int // year, month, day, hour, minute
		start, end int64
		wantActive bool
		wantDate   servicedate.Date
	}{
		// Noon less twelve hours is 01:00 EDT, so a 00:00-01:00 trip hasn't started at 00:30.
		{"clocks go back", "America/New_York", [5]int{2026, 11, 1, 0, 30}, 0, hour,
			false, servicedate.New(2026, time.November, 1)},
		// 01:30 on Sunday is 24:30 on Saturday's service, because 00:00-01:00 is skipped.
		{"clocks go forward at midnight", "America/Santiago", [5]int{2026, 9, 6, 1, 30}, 24 * hour, 25 * hour,
			true, servicedate.New(2026, time.September, 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.timezone)
			require.NoError(t, err)

			serviceID := fmt.Sprintf("start-svc-%d", i)
			_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
				ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
				StartDate: "20260101", EndDate: "20261231",
			})
			require.NoError(t, err)

			nominalID, activeID := serviceID+"-nominal", serviceID+"-active"
			for _, trip := range []struct {
				id         string
				start, end int64
			}{{nominalID, 12 * hour, 13 * hour}, {activeID, tc.start, tc.end}} {
				_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
					ID: trip.id, RouteID: routes[0].ID, ServiceID: serviceID,
					BlockID:          nulls.String(serviceID + "-block"),
					MinArrivalTime:   nulls.Int64(trip.start),
					MaxDepartureTime: nulls.Int64(trip.end),
				})
				require.NoError(t, err)
			}

			now := time.Date(tc.now[0], time.Month(tc.now[1]), tc.now[2], tc.now[3], tc.now[4], 0, 0, loc)
			want := nominalID
			if tc.wantActive {
				want = activeID
			}
			got, gotDate := api.resolveActiveTripID(ctx, nominalID, now)
			assert.Equal(t, want, got)
			assert.Equal(t, tc.wantDate, gotDate)
		})
	}
}

// TestVehicleSituationRefs_InterlinedActiveRouteAlert covers the cross-route
// case the RABA fixture cannot produce, since none of its blocks span two
// routes. An alert informed about the active trip's route has to be resolved
// with that route, not with the route the vehicle nominally reports.
func TestVehicleSituationRefs_InterlinedActiveRouteAlert(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const (
		agencyID     = "SituAgency"
		nominalRoute = "SituRouteNominal"
		activeRoute  = "SituRouteActive"
		alertID      = "alert-active-route-only"
	)

	informedRoute := activeRoute
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: alertID,
		InformedEntities: []gtfs.AlertInformedEntity{
			{RouteID: &informedRoute},
		},
	})

	routeByID := map[string]gtfsdb.Route{
		nominalRoute: {ID: nominalRoute, AgencyID: agencyID},
		activeRoute:  {ID: activeRoute, AgencyID: agencyID},
	}

	refs := api.vehicleSituationRefs(context.Background(),
		tripRouteRef{tripID: "situ-active-trip", routeID: activeRoute},
		tripRouteRef{tripID: "situ-nominal-trip", routeID: nominalRoute},
		routeByID,
	)

	found := false
	for _, ref := range refs {
		if ref.Alert.ID == alertID {
			found = true
			break
		}
	}
	assert.True(t, found, "an alert on the active trip's route must be looked up with that route, not the nominal one")
}

// TestBuildVehicleStatus_ActiveTripUsesActiveTripOwnAgency guards #1987:
// when a block mixes trips from two agencies and vehicle.Trip identifies
// an active trip belonging to another agency, activeTripId must be built
// with the active trip's own route agency (X_tA) rather than the queried
// agency (Y_tA).
func TestBuildVehicleStatus_ActiveTripUsesActiveTripOwnAgency(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "two-agency-block.zip"))
	defer api.Shutdown()
	ctx := context.Background()

	now := time.Now()
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Timestamp: &now,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ID: "tA"},
		},
	}

	status := models.NewTripStatus()
	api.BuildVehicleStatus(ctx, vehicle, "tB", "Y", status, now)

	assert.Equal(t, "X_tA", status.ActiveTripID, "activeTripId must use active trip's own agency")
}
