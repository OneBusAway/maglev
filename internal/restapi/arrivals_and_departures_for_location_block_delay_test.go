package restapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

func TestLocationBlockDelayBeforeMaxCount(t *testing.T) {
	tests := []struct {
		name          string
		updateTrip    string
		priorEnd      string
		wantPredicted string
		wantTrips     []string
	}{
		{"scheduled", "", "12:00:00", "", []string{"A", "B"}},
		{"direct delay", "A", "12:00:00", "12:10", []string{"B", "A"}},
		{"inherited delay", "prior", "12:00:00", "12:10", []string{"B", "A"}},
		{"inherited delay with six minutes of slack", "prior", "11:54:00", "12:04", []string{"A", "B"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := nearbyIntervalFiles()
			files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\ns,Platform,37,-122\nx,Transfer,37.01,-122\ny,Terminal,37.02,-122\n"
			files["trips.txt"] = "route_id,service_id,trip_id,block_id\nbus,svc,prior,one\nbus,svc,A,one\nbus,svc,B,two\n"
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"prior,11:40:00,11:40:00,y,1\nprior," + tt.priorEnd + "," + tt.priorEnd + ",x,2\n" +
				"A,12:00:00,12:00:00,x,1\nA,12:02:00,12:02:00,s,2\nA,12:20:00,12:20:00,y,3\n" +
				"B,12:05:00,12:05:00,s,1\nB,12:20:00,12:20:00,y,2\n"
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "block-delay.zip", files)
			if tt.updateTrip != "" {
				delay := 8 * time.Minute
				api.GtfsManager.MockAddTripUpdate(tt.updateTrip, &delay, nil)
			}

			const query = "/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=37&lon=-122&radius=20&time=1794225600000"
			for _, count := range []string{"2", "1"} {
				resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, query+"&maxCount="+count)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				limited := count == "1"
				assert.Equal(t, limited, model.Data.Entry.LimitExceeded)
				want := tt.wantTrips
				if limited {
					want = want[:1]
				}
				tripIDs := make([]string, 0, len(want))
				for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
					tripIDs = append(tripIDs, arrival.TripID)
					if arrival.TripID == nearbyIntervalAgencyID+"_A" && tt.wantPredicted != "" {
						assert.True(t, arrival.Predicted)
						assert.Equal(t, tt.wantPredicted, arrival.PredictedArrivalTime.UTC().Format("15:04"))
					} else {
						assert.True(t, arrival.PredictedArrivalTime.IsZero())
					}
				}
				wantIDs := make([]string, len(want))
				for i, id := range want {
					wantIDs[i] = nearbyIntervalAgencyID + "_" + id
				}
				assert.Equal(t, wantIDs, tripIDs, "maxCount=%s", count)
			}
		})
	}
}

func TestLocationArrivalsDiscardPredictionsOverOneHourLate(t *testing.T) {
	tests := []struct {
		name          string
		delay         time.Duration
		wantPredicted bool
	}{
		{"59 minutes late stays predicted", 59 * time.Minute, true},
		{"61 minutes late is discarded", 61 * time.Minute, false},
		{"3 hours late is discarded", 3 * time.Hour, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := nearbyIntervalFiles()
			files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\ns,Platform,37,-122\ny,Terminal,37.02,-122\n"
			files["trips.txt"] = "route_id,service_id,trip_id,block_id\nbus,svc,A,one\n"
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"A,12:02:00,12:02:00,s,1\nA,12:20:00,12:20:00,y,2\n"
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "stale-delay.zip", files)
			delay := tt.delay
			api.GtfsManager.MockAddTripUpdate("A", &delay, nil)

			const query = "/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=37&lon=-122&radius=20&time=1794225600000"
			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, query)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures)

			arrival := model.Data.Entry.ArrivalsAndDepartures[0]
			assert.Equal(t, tt.wantPredicted, arrival.Predicted)
			if tt.wantPredicted {
				assert.False(t, arrival.PredictedArrivalTime.IsZero())
			} else {
				assert.True(t, arrival.PredictedArrivalTime.IsZero())
				assert.True(t, arrival.PredictedDepartureTime.IsZero())
			}
			require.NotNil(t, arrival.TripStatus)
			assert.Equal(t, arrival.Predicted, arrival.TripStatus.Predicted)
		})
	}
}
