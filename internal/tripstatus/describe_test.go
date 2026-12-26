package tripstatus

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/gtfstest"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/utils"
)

// newBlockTrips returns a Trips at 08:40 on a Thursday, for an agency whose ID contains
// an underscore. One bus runs t1, t2 and t3 in turn, on weekdays only.
func newBlockTrips(t *testing.T) (*Trips, *gtfs.Manager) {
	manager := gtfstest.NewManagerFromFiles(t, map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"my_agency,My Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r1,my_agency,R1,Route One,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,0,0,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop One,37.7749,-122.4194\n" + "s2,Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\n" +
			"r1,svc,t1,b1\n" + "r1,svc,t2,b1\n" + "r1,svc,t3,b1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" + "t1,08:20:00,08:20:00,s2,2\n" +
			"t2,08:30:00,08:30:00,s2,1\n" + "t2,08:50:00,08:50:00,s1,2\n" +
			"t3,09:00:00,09:00:00,s1,1\n" + "t3,09:20:00,09:20:00,s2,2\n",
	})
	now := time.Date(2025, 6, 12, 8, 40, 0, 0, time.UTC)
	return NewTrips(manager, clock.NewMockClock(now)), manager
}

// A published ID can't be split at its first underscore, since the agency ID can
// contain one. Every stop and trip that the entry names must be in the references.
func TestDescribeMentionsWhatTheEntryNamesWhenAgencyIDHasUnderscore(t *testing.T) {
	ctx := context.Background()
	trips, manager := newBlockTrips(t)
	description, err := trips.Describe(ctx, Request{
		AgencyID: "my_agency", TripID: "t2", Parts: Parts{Status: true, Schedule: true},
	})
	require.NoError(t, err)
	entry := description.Entry
	require.NotNil(t, entry.Status)
	require.NotNil(t, entry.Schedule)
	assert.Equal(t, "my_agency_t2", entry.Status.ActiveTripID)
	assert.Equal(t, "my_agency_t3", entry.Schedule.NextTripID)

	builder := reference.NewBuilder(manager, gtfs.NewAdvancedDirectionCalculator(manager.GtfsDB.Queries))
	references, err := builder.Build(ctx, description.Mentions)
	require.NoError(t, err)
	var tripIDs, stopIDs []string
	for _, trip := range references.Trips {
		tripIDs = append(tripIDs, trip.ID)
	}
	for _, stop := range references.Stops {
		stopIDs = append(stopIDs, stop.ID)
	}
	assert.ElementsMatch(t, []string{"my_agency_t1", "my_agency_t2", "my_agency_t3"}, tripIDs)
	assert.ElementsMatch(t, []string{"my_agency_s1", "my_agency_s2"}, stopIDs)
}

func TestDescribeOnServiceDate(t *testing.T) {
	trips, _ := newBlockTrips(t)
	for date, want := range map[string]error{"2025-06-13": nil, "2025-06-14": ErrNotInService} { // Friday, Saturday
		day, ok := utils.ParseRequestTime(date, time.DateOnly)
		require.True(t, ok)
		_, err := trips.Describe(context.Background(), Request{AgencyID: "my_agency", TripID: "t2", ServiceDate: day})
		assert.ErrorIs(t, err, want, date)
	}
}
