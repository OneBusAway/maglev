package gtfsdb

import (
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

	if err := ValidateAndFilterGTFSData(data, nil); err != nil {
		t.Fatalf("expected validation to succeed, got error: %v", err)
	}

	// stop2's orphan parent and stop4's coordinateless parent should be cleared.
	var stop2, stop3, stop4 *gtfs.Stop
	for i := range data.Stops {
		switch data.Stops[i].Id {
		case "stop2":
			stop2 = &data.Stops[i]
		case "stop3":
			stop3 = &data.Stops[i]
		case "stop4":
			stop4 = &data.Stops[i]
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
}

func windowedLocationStopTime(loc *gtfs.Location, seq int) gtfs.ScheduledStopTime {
	start := 5 * time.Hour
	end := 18 * time.Hour
	return gtfs.ScheduledStopTime{
		StopSequence: seq,
		PickupType:   gtfs.PickupDropOffPolicy_PhoneAgency,
		DropOffType:  gtfs.PickupDropOffPolicy_No,
		Flex: &gtfs.FlexStopTime{
			Location:                 loc,
			StartPickupDropOffWindow: &start,
			EndPickupDropOffWindow:   &end,
		},
	}
}

func TestValidateAndFilterGTFSData_FlexRecords(t *testing.T) {
	zone := &gtfs.Location{Id: "zone_a"}

	tests := []struct {
		name        string
		mutate      func(d *gtfs.Static)
		wantErr     string
		wantTripIDs []string
	}{
		{
			name: "zero stops is fine when locations exist",
			mutate: func(d *gtfs.Static) {
				d.Stops = nil
				d.Locations = []gtfs.Location{*zone}
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					windowedLocationStopTime(zone, 1),
					windowedLocationStopTime(zone, 2),
				}
			},
			wantTripIDs: []string{"trip1"},
		},
		{
			name: "zero stops and zero locations is fatal",
			mutate: func(d *gtfs.Static) {
				d.Stops = nil
				d.Locations = nil
			},
			wantErr: "no stops found",
		},
		{
			name: "record referencing both a stop and a location drops the trip",
			mutate: func(d *gtfs.Static) {
				d.Locations = []gtfs.Location{*zone}
				st := windowedLocationStopTime(zone, 1)
				st.Stop = &d.Stops[0]
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{st, windowedLocationStopTime(zone, 2)}
			},
			wantTripIDs: nil,
			wantErr:     "every trip was filtered out",
		},
		{
			name: "timed record without a stop drops the trip",
			mutate: func(d *gtfs.Static) {
				d.Locations = []gtfs.Location{*zone}
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					{StopSequence: 1, Flex: &gtfs.FlexStopTime{Location: zone}},
					windowedLocationStopTime(zone, 2),
				}
			},
			wantErr: "every trip was filtered out",
		},
		{
			name: "timed record with an empty stop id and a location drops the trip",
			mutate: func(d *gtfs.Static) {
				d.Locations = []gtfs.Location{*zone}
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{
					{Stop: &gtfs.Stop{Id: ""}, StopSequence: 1, Flex: &gtfs.FlexStopTime{Location: zone}},
					windowedLocationStopTime(zone, 2),
				}
			},
			wantErr: "every trip was filtered out",
		},
		{
			name: "windowed stop record is kept",
			mutate: func(d *gtfs.Static) {
				st := windowedLocationStopTime(nil, 1)
				st.Stop = &d.Stops[0]
				d.Trips[0].StopTimes = []gtfs.ScheduledStopTime{st, windowedLocationStopTime(nil, 2)}
				d.Trips[0].StopTimes[1].Stop = &d.Stops[0]
			},
			wantTripIDs: []string{"trip1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := createValidGTFS()
			tt.mutate(data)
			err := ValidateAndFilterGTFSData(data, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got []string
			for _, trip := range data.Trips {
				got = append(got, trip.ID)
			}
			if strings.Join(got, ",") != strings.Join(tt.wantTripIDs, ",") {
				t.Fatalf("want trips %v, got %v", tt.wantTripIDs, got)
			}
		})
	}
}
