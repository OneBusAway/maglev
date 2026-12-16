package gtfsdb

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
)

// Helper function to create a minimal, structurally valid GTFS dataset
func createValidGTFS() *gtfs.Static {
	agency := gtfs.Agency{Id: "agency1", Name: "Test Agency"}
	route := gtfs.Route{Id: "route1", Agency: &agency}

	lat, lon := 47.6, -122.3
	stop := gtfs.Stop{Id: "stop1", Latitude: &lat, Longitude: &lon}

	service := gtfs.Service{Id: "service1", Monday: true}

	trip := gtfs.ScheduledTrip{
		ID:      "trip1",
		Route:   &route,
		Service: &service,
		StopTimes: []gtfs.ScheduledStopTime{
			{Stop: &stop, StopSequence: 1},
			{Stop: &stop, StopSequence: 2},
		},
	}

	return &gtfs.Static{
		Agencies: []gtfs.Agency{agency},
		Routes:   []gtfs.Route{route},
		Stops:    []gtfs.Stop{stop},
		Services: []gtfs.Service{service},
		Trips:    []gtfs.ScheduledTrip{trip},
	}
}

func TestValidateAndFilterGTFSData_Valid(t *testing.T) {
	data := createValidGTFS()
	err := ValidateAndFilterGTFSData(data, nil)
	if err != nil {
		t.Fatalf("expected valid GTFS data to pass validation, got error: %v", err)
	}
}

func TestValidateAndFilterGTFSData_MissingEntities(t *testing.T) {
	tests := []struct {
		name        string
		startNil    bool
		mutate      func(*gtfs.Static) *gtfs.Static
		errContains string
	}{
		{
			name:        "nil data",
			startNil:    true,
			mutate:      func(d *gtfs.Static) *gtfs.Static { return nil },
			errContains: "parsed GTFS data is nil",
		},
		{
			name:        "missing agencies",
			mutate:      func(d *gtfs.Static) *gtfs.Static { d.Agencies = nil; return d },
			errContains: "no agencies found",
		},
		{
			name:        "missing routes",
			mutate:      func(d *gtfs.Static) *gtfs.Static { d.Routes = nil; return d },
			errContains: "no routes found",
		},
		{
			name:        "missing stops",
			mutate:      func(d *gtfs.Static) *gtfs.Static { d.Stops = nil; return d },
			errContains: "no stops found",
		},
		{
			name:        "missing trips",
			mutate:      func(d *gtfs.Static) *gtfs.Static { d.Trips = nil; return d },
			errContains: "no trips found",
		},
		{
			name:        "missing services",
			mutate:      func(d *gtfs.Static) *gtfs.Static { d.Services = nil; return d },
			errContains: "no service calendars",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var data *gtfs.Static
			if !tc.startNil {
				data = createValidGTFS()
			}
			data = tc.mutate(data)

			err := ValidateAndFilterGTFSData(data, nil)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.errContains) {
				t.Errorf("expected error to contain %q, got %q", tc.errContains, err.Error())
			}
		})
	}
}

func TestValidateAndFilterGTFSData_CalendarDatesOnly(t *testing.T) {
	data := createValidGTFS()

	// Turn off all regular weekly service
	data.Services[0].Monday = false
	data.Services[0].Tuesday = false
	data.Services[0].Wednesday = false
	data.Services[0].Thursday = false
	data.Services[0].Friday = false
	data.Services[0].Saturday = false
	data.Services[0].Sunday = false

	// Add an exception date instead
	data.Services[0].AddedDates = []time.Time{
		time.Now(),
	}

	err := ValidateAndFilterGTFSData(data, nil)
	if err != nil {
		t.Fatalf("expected valid GTFS data with only calendar_dates to pass validation, got error: %v", err)
	}
}

func TestValidateAndFilterGTFSData_ForeignKeys_Filtering(t *testing.T) {
	tests := []struct {
		name          string
		mutate        func(*gtfs.Static)
		expectedTrips int
		expectError   bool
	}{
		{
			name: "one valid and one missing route trip - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].Route = nil
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "trip with empty route ID - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].Route = &gtfs.Route{Id: ""}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "one valid and one missing service trip - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].Service = nil
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "trip with empty service ID - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].Service = &gtfs.Service{Id: ""}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "one valid and one missing stop times trip - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].StopTimes = nil
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "one valid and one single-stop trip - filters short",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				d.Trips[0].StopTimes = d.Trips[0].StopTimes[:1:1]
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "one valid and one missing stop in stop times - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				// Give the broken trip its own fresh StopTimes slice so it doesn't mutate the valid trip.
				// Two stop times, so the trip reaches the stop check and isn't dropped as too short.
				valid := d.Trips[1].StopTimes[0]
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: nil, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "stop time with empty stop ID - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				// Give the broken trip its own fresh StopTimes slice, two long so it isn't too short
				valid := d.Trips[1].StopTimes[0]
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: &gtfs.Stop{Id: ""}, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "stop time with coordinateless stop - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				valid := d.Trips[1].StopTimes[0]
				noCoord := gtfs.Stop{Id: "nocoord"}
				d.Stops = append(d.Stops, noCoord)
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: &noCoord, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "stop time with NaN coordinates - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				valid := d.Trips[1].StopTimes[0]
				nanLat, lon := math.NaN(), -122.3
				nanStop := gtfs.Stop{Id: "nanstop", Latitude: &nanLat, Longitude: &lon}
				d.Stops = append(d.Stops, nanStop)
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: &nanStop, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "stop time with Inf coordinates - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				valid := d.Trips[1].StopTimes[0]
				lat, infLon := 47.6, math.Inf(1)
				infStop := gtfs.Stop{Id: "infstop", Latitude: &lat, Longitude: &infLon}
				d.Stops = append(d.Stops, infStop)
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: &infStop, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "stop time with swapped out-of-range coordinates - filters invalid",
			mutate: func(d *gtfs.Static) {
				d.Trips = append(d.Trips, d.Trips[0])
				valid := d.Trips[1].StopTimes[0]
				swappedLat, swappedLon := -122.3, 47.6
				swappedStop := gtfs.Stop{Id: "swappedstop", Latitude: &swappedLat, Longitude: &swappedLon}
				d.Stops = append(d.Stops, swappedStop)
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					valid,
					{Stop: &swappedStop, StopSequence: 2},
				}
			},
			expectedTrips: 1,
			expectError:   false,
		},
		{
			name: "all trips invalid returns error",
			mutate: func(d *gtfs.Static) {
				d.Trips[0].StopTimes = nil
			},
			expectedTrips: 0,
			expectError:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data := createValidGTFS()
			tc.mutate(data)

			err := ValidateAndFilterGTFSData(data, nil)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error since all trips are filtered, got nil")
				}
				if !strings.Contains(err.Error(), "every trip was filtered out") {
					t.Errorf("unexpected error message: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("did not expect error, got: %v", err)
				}
				if len(data.Trips) != tc.expectedTrips {
					t.Errorf("expected %d trip(s) remaining, got %d", tc.expectedTrips, len(data.Trips))
				}
			}
		})
	}
}

func TestValidateAndFilterGTFSData_OrphanedParentStation(t *testing.T) {
	data := createValidGTFS()

	// Add a second stop that references a non-existent parent station.
	lat, lon := 47.61, -122.31
	orphanParent := gtfs.Stop{Id: "missing-parent"}
	data.Stops = append(data.Stops, gtfs.Stop{
		Id:        "stop2",
		Latitude:  &lat,
		Longitude: &lon,
		Parent:    &orphanParent,
	})

	// Add a third stop with a valid parent_station reference; it should be preserved.
	validParent := data.Stops[0]
	data.Stops = append(data.Stops, gtfs.Stop{
		Id:        "stop3",
		Latitude:  &lat,
		Longitude: &lon,
		Parent:    &validParent,
	})

	// Add a fourth stop whose parent_station exists in Stops but lacks coordinates; it should be cleared.
	noCoordParent := gtfs.Stop{Id: "coordinateless-parent"}
	data.Stops = append(data.Stops, noCoordParent, gtfs.Stop{
		Id:        "stop4",
		Latitude:  &lat,
		Longitude: &lon,
		Parent:    &noCoordParent,
	})

	// Add stops whose parent_station has NaN, Inf, or out-of-range coordinates; they should be cleared.
	nanLat, infLon := math.NaN(), math.Inf(1)
	swappedLat, swappedLon := -122.3, 47.6
	nanParent := gtfs.Stop{Id: "nan-parent", Latitude: &nanLat, Longitude: &lon}
	infParent := gtfs.Stop{Id: "inf-parent", Latitude: &lat, Longitude: &infLon}
	swappedParent := gtfs.Stop{Id: "swapped-parent", Latitude: &swappedLat, Longitude: &swappedLon}
	data.Stops = append(data.Stops, nanParent, infParent, swappedParent,
		gtfs.Stop{
			Id:        "stop5",
			Latitude:  &lat,
			Longitude: &lon,
			Parent:    &nanParent,
		},
		gtfs.Stop{
			Id:        "stop6",
			Latitude:  &lat,
			Longitude: &lon,
			Parent:    &infParent,
		},
		gtfs.Stop{
			Id:        "stop7",
			Latitude:  &lat,
			Longitude: &lon,
			Parent:    &swappedParent,
		},
	)

	if err := ValidateAndFilterGTFSData(data, nil); err != nil {
		t.Fatalf("expected validation to succeed, got error: %v", err)
	}

	// stop2's orphan parent and stop4/stop5/stop6/stop7's unstored parents should be cleared.
	var stop2, stop3, stop4, stop5, stop6, stop7 *gtfs.Stop
	for i := range data.Stops {
		switch data.Stops[i].Id {
		case "stop2":
			stop2 = &data.Stops[i]
		case "stop3":
			stop3 = &data.Stops[i]
		case "stop4":
			stop4 = &data.Stops[i]
		case "stop5":
			stop5 = &data.Stops[i]
		case "stop6":
			stop6 = &data.Stops[i]
		case "stop7":
			stop7 = &data.Stops[i]
		}
	}
	if stop2 == nil {
		t.Fatal("stop2 was unexpectedly removed")
	}
	if stop2.Parent != nil {
		t.Errorf("expected stop2.Parent to be cleared, got %+v", stop2.Parent)
	}

	// stop3's valid parent reference should be preserved.
	if stop3 == nil {
		t.Fatal("stop3 was unexpectedly removed")
	}
	if stop3.Parent == nil || stop3.Parent.Id != validParent.Id {
		t.Errorf("expected stop3.Parent to reference %q, got %+v", validParent.Id, stop3.Parent)
	}

	if stop4 == nil {
		t.Fatal("stop4 was unexpectedly removed")
	}
	if stop4.Parent != nil {
		t.Errorf("expected stop4.Parent to be cleared, got %+v", stop4.Parent)
	}
	if stop5 == nil {
		t.Fatal("stop5 was unexpectedly removed")
	}
	if stop5.Parent != nil {
		t.Errorf("expected stop5.Parent to be cleared, got %+v", stop5.Parent)
	}
	if stop6 == nil {
		t.Fatal("stop6 was unexpectedly removed")
	}
	if stop6.Parent != nil {
		t.Errorf("expected stop6.Parent to be cleared, got %+v", stop6.Parent)
	}
	if stop7 == nil {
		t.Fatal("stop7 was unexpectedly removed")
	}
	if stop7.Parent != nil {
		t.Errorf("expected stop7.Parent to be cleared, got %+v", stop7.Parent)
	}
}

func TestCoordinatesStorable(t *testing.T) {
	tests := []struct {
		name string
		lat  float64
		lon  float64
		want bool
	}{
		{name: "origin", lat: 0, lon: 0, want: true},
		{name: "min bounds", lat: -90, lon: -180, want: true},
		{name: "max bounds", lat: 90, lon: 180, want: true},
		{name: "valid seattle", lat: 47.6, lon: -122.3, want: true},
		{name: "swapped seattle", lat: -122.3, lon: 47.6, want: false},
		{name: "lat above 90", lat: 95.0, lon: -122.3, want: false},
		{name: "lat below -90", lat: -90.0001, lon: 0, want: false},
		{name: "lon above 180", lat: 47.6, lon: 185.0, want: false},
		{name: "lon below -180", lat: 47.6, lon: -180.0001, want: false},
		{name: "nan lat", lat: math.NaN(), lon: -122.3, want: false},
		{name: "nan lon", lat: 47.6, lon: math.NaN(), want: false},
		{name: "pos inf lat", lat: math.Inf(1), lon: -122.3, want: false},
		{name: "neg inf lon", lat: 47.6, lon: math.Inf(-1), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := coordinatesStorable(tc.lat, tc.lon); got != tc.want {
				t.Errorf("coordinatesStorable(%v, %v) = %v, want %v", tc.lat, tc.lon, got, tc.want)
			}
		})
	}
}
