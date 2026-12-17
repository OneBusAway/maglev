package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/servicedate"
)

// firstAgencyDB counts GetFirstAgencyID reads and can make them fail, leaving
// every other query alone.
type firstAgencyDB struct {
	gtfsdb.DBTX
	reads int
	fail  bool
}

func (db *firstAgencyDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.HasPrefix(query, "-- name: GetFirstAgencyID") {
		db.reads++
		if db.fail {
			return db.DBTX.QueryRowContext(ctx, "SELECT id FROM first_agency_read_failure")
		}
	}
	return db.DBTX.QueryRowContext(ctx, query, args...)
}

// swapInFirstAgencyDB routes api's queries through a firstAgencyDB for the rest
// of the test.
func swapInFirstAgencyDB(t *testing.T, api *RestAPI) *firstAgencyDB {
	t.Helper()
	db := api.GtfsManager.GtfsDB
	original := db.Queries
	t.Cleanup(func() { db.Queries = original })
	wrapped := &firstAgencyDB{DBTX: db.DB}
	db.Queries = gtfsdb.New(wrapped)
	return wrapped
}

func TestSituationAgencyFallback(t *testing.T) {
	explicit := "explicit"
	route := "r1"
	withoutAgency := internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "alert", InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &route}}}}

	tests := []struct {
		name      string
		agencies  []string
		alert     internalgtfs.FeedAlert
		fail      bool
		wantID    string
		wantReads int
		wantErr   bool
	}{
		{
			name:     "explicit agency needs no read",
			agencies: []string{"b", "a"},
			alert:    internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "alert", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &explicit}}}},
			wantID:   "explicit_alert",
		},
		{
			name:     "configured feed agency needs no read",
			agencies: []string{"b", "a"},
			alert:    internalgtfs.FeedAlert{Alert: withoutAgency.Alert, FeedAgencyID: "feed"},
			wantID:   "feed_alert",
		},
		{
			name:      "lowest of several static agencies",
			agencies:  []string{"b", "a", "c"},
			alert:     withoutAgency,
			wantID:    "a_alert",
			wantReads: 1,
		},
		{
			name:      "no agencies leaves the ID unprefixed",
			alert:     withoutAgency,
			wantID:    "alert",
			wantReads: 1,
		},
		{
			name:      "a failed read is an error, not an empty table",
			agencies:  []string{"a"},
			alert:     withoutAgency,
			fail:      true,
			wantID:    "alert",
			wantReads: 1,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := gtfsdb.NewClient(gtfsdb.Config{DBPath: ":memory:", Env: appconf.Test})
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			for _, id := range tt.agencies {
				_, err := client.Queries.CreateAgency(t.Context(), gtfsdb.CreateAgencyParams{ID: id, Name: id, Url: "http://example.com", Timezone: "UTC"})
				require.NoError(t, err)
			}
			db := &firstAgencyDB{DBTX: client.DB, fail: tt.fail}
			fallback := &situationAgencyFallback{queries: gtfsdb.New(db)}

			// Every helper of a request shares the fallback, so repeated
			// calls must not read again, whether the first read worked or not.
			for range 3 {
				refs := fallback.refs(t.Context(), []internalgtfs.FeedAlert{tt.alert})
				require.Len(t, refs, 1)
				assert.Equal(t, tt.wantID, refs[0].ID)
			}
			assert.Equal(t, tt.wantReads, db.reads)
			if tt.wantErr {
				assert.Error(t, fallback.err())
			} else {
				assert.NoError(t, fallback.err())
			}
		})
	}
}

func TestAnyAlertNeedsStaticAgency(t *testing.T) {
	agency, empty, route := "a", "", "r1"
	tests := []struct {
		name  string
		alert internalgtfs.FeedAlert
		want  bool
	}{
		{name: "no entities", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x"}}, want: true},
		{name: "entity without agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &route}}}}, want: true},
		{name: "empty agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &empty}}}}, want: true},
		// The ID takes "a", but the route-only entity is qualified with the fallback.
		{name: "one entity without agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency}, {RouteID: &route}}}}, want: true},
		{name: "every entity has an agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency}}}}, want: false},
		{name: "feed agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x"}, FeedAgencyID: "f"}, want: false},
		{name: "alert without ID is dropped", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, anyAlertNeedsStaticAgency([]internalgtfs.FeedAlert{tt.alert}))
		})
	}
}

// agencylessTripID is a RABA trip on route 154 that serves stop 4062.
const agencylessTripID = "5d4ecd88-ea88-4e7b-aa8f-ae46985a6e32"

// addAgencylessStopAlerts adds two alerts on stop 4062 and one on route 154 that
// name no agency, on a feed with no agency-ids, so their situation IDs take the
// first static agency.
func addAgencylessStopAlerts(api *RestAPI) {
	stop, route := "4062", "154"
	for _, id := range []string{"agencyless-1", "agencyless-2"} {
		api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
			ID:               id,
			InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stop}},
			Header:           []gtfs.AlertText{{Text: id, Language: "en"}},
		})
	}
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               "agencyless-route",
		InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &route}},
		Header:           []gtfs.AlertText{{Text: "route", Language: "en"}},
	})
}

// TestSituationAgencyFallbackReadFailureFailsRequest checks that each endpoint
// building situation IDs answers 500 when the first agency can't be read, rather
// than publishing IDs without their prefix.
func TestSituationAgencyFallbackReadFailureFailsRequest(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
	}{
		{name: "situation", endpoint: "/api/where/situation/25_agencyless-1.json?key=TEST"},
		{name: "arrivals-and-departures-for-stop", endpoint: "/api/where/arrivals-and-departures-for-stop/25_4062.json?key=TEST"},
		{name: "arrivals-and-departures-for-location", endpoint: arrivalsForLocationURL(arrivalsForLocationCenter)},
		{name: "trip-details", endpoint: "/api/where/trip-details/25_" + agencylessTripID + ".json?key=TEST"},
		{name: "trips-for-route", endpoint: "/api/where/trips-for-route/25_154.json?key=TEST"},
		{name: "arrival-and-departure-for-stop", endpoint: fmt.Sprintf("/api/where/arrival-and-departure-for-stop/25_4062.json?key=TEST&tripId=25_%s&serviceDate=%d",
			agencylessTripID, servicedate.Of(arrivalsTestClock).Midnight(arrivalsTestClock.Location()).UnixMilli())},
		{name: "trip-for-vehicle", endpoint: "/api/where/trip-for-vehicle/25_agencyless-vehicle.json?key=TEST"},
		{name: "vehicles-for-agency", endpoint: "/api/where/vehicles-for-agency/25.json?key=TEST"},
		{name: "trips-for-location", endpoint: "/api/where/trips-for-location.json?key=TEST&lat=40.539367&lon=-122.34952&latSpan=0.5&lonSpan=0.5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
			addAgencylessStopAlerts(api)
			api.GtfsManager.MockAddVehicle("agencyless-vehicle", agencylessTripID, "154")
			db := swapInFirstAgencyDB(t, api)
			db.fail = true

			resp, model := callAPIHandler[models.ResponseModel](t, api, tt.endpoint)

			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, http.StatusInternalServerError, model.Code)
			assert.Equal(t, 1, db.reads)
		})
	}
}

// TestSituationAgencyFallbackReadsOncePerRequest checks that a request with
// several alerts needing the fallback reads the first agency once.
func TestSituationAgencyFallbackReadsOncePerRequest(t *testing.T) {
	api := createTestApiWithFeed(t, filepath.Join("../../testdata", "raba.zip"))
	addAgencylessStopAlerts(api)
	db := swapInFirstAgencyDB(t, api)

	type entry struct {
		SituationIDs []string `json:"situationIds"`
	}
	resp, model := callAPIHandler[EntryResponse[entry]](t, api, "/api/where/arrivals-and-departures-for-stop/25_4062.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.ElementsMatch(t, []string{"25_agencyless-1", "25_agencyless-2", "25_agencyless-route"}, model.Data.Entry.SituationIDs)
	assert.Equal(t, 1, db.reads)
}

// TestSituationAgencyFallbackSeesChangedFirstAgency checks that a new request
// uses the first agency the database holds now, though the API never reloaded:
// another process may have replaced the feed.
func TestSituationAgencyFallbackSeesChangedFirstAgency(t *testing.T) {
	api := createTestApiWithFeed(t, filepath.Join("../../testdata", "raba.zip"))
	addAgencylessStopAlerts(api)

	resp, _ := callAPIHandler[models.ResponseModel](t, api, "/api/where/situation/25_agencyless-1.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	_, err := api.GtfsManager.GtfsDB.DB.Exec(`INSERT INTO agencies (id, name, url, timezone) VALUES ('1', 'Earlier', 'http://example.com', 'America/Los_Angeles')`)
	require.NoError(t, err)

	resp, model := callAPIHandler[models.ResponseModel](t, api, "/api/where/situation/1_agencyless-1.json?key=TEST")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the new first agency prefixes the situation ID")
	assert.Equal(t, http.StatusOK, model.Code)

	resp, _ = callAPIHandler[models.ResponseModel](t, api, "/api/where/situation/25_agencyless-1.json?key=TEST")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "the old prefix no longer names the alert")
}

// TestSituationReferencesUseStoredFallbackAgency checks that the reference block
// qualifies an agencyless entity with the agency its ref was built with, even when
// another ref of the response was built before the fallback was read and carries "".
func TestSituationReferencesUseStoredFallbackAgency(t *testing.T) {
	api := createTestApi(t)
	explicit, route := "explicit", "missing-route"
	withAgency := internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "with-agency", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &explicit}}}}
	withoutAgency := internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "without-agency", InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &route}}}}

	built := append(situationRefsFromAlerts([]internalgtfs.FeedAlert{withAgency}, ""),
		situationRefsFromAlerts([]internalgtfs.FeedAlert{withoutAgency}, "fallback")...)

	for name, refs := range map[string][]situationRef{
		"empty value first": built,
		"empty value last":  {built[1], built[0]},
	} {
		t.Run(name, func(t *testing.T) {
			situations := api.situationReferences(t.Context(), refs)
			require.Len(t, situations, 2)
			for _, situation := range situations {
				if situation.ID != "fallback_without-agency" {
					continue
				}
				require.Len(t, situation.AllAffects, 1)
				assert.Equal(t, "fallback_missing-route", situation.AllAffects[0].RouteID)
				return
			}
			t.Fatal("no situation for the agencyless alert")
		})
	}
}
