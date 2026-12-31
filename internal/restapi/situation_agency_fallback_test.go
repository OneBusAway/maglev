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

// resolvedAgencyFallback returns a fallback that has already read id.
func resolvedAgencyFallback(id string) *situationAgencyFallback {
	return &situationAgencyFallback{loaded: true, id: id}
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

func TestSituationIDNeedsStaticAgency(t *testing.T) {
	agency, empty, route := "a", "", "r1"
	tests := []struct {
		name  string
		alert internalgtfs.FeedAlert
		want  bool
	}{
		{name: "no entities", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x"}}, want: true},
		{name: "entity without agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &route}}}}, want: true},
		{name: "empty agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &empty}}}}, want: true},
		{name: "one entity without agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency}, {RouteID: &route}}}}, want: false},
		{name: "feed agency", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "x"}, FeedAgencyID: "f"}, want: false},
		{name: "alert without ID is dropped", alert: internalgtfs.FeedAlert{Alert: gtfs.Alert{}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, situationIDNeedsStaticAgency(tt.alert))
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
	for name, endpoint := range situationEndpoints("25_agencyless-1") {
		for _, query := range []string{"", "&includeReferences=false"} {
			t.Run(name+query, func(t *testing.T) {
				api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
				addAgencylessStopAlerts(api)
				api.GtfsManager.MockAddVehicle("agencyless-vehicle", agencylessTripID, "154")
				db := swapInFirstAgencyDB(t, api)
				db.fail = true

				resp, model := callAPIHandler[models.ResponseModel](t, api, endpoint+query)

				assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
				assert.Equal(t, http.StatusInternalServerError, model.Code)
				assert.Equal(t, 1, db.reads)
			})
		}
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

// situationEndpoints lists one request per endpoint that builds situations. Each
// reaches an alert on stop 4062 or route 154.
func situationEndpoints(situationID string) map[string]string {
	return map[string]string{
		"situation":                            "/api/where/situation/" + situationID + ".json?key=TEST",
		"arrivals-and-departures-for-stop":     "/api/where/arrivals-and-departures-for-stop/25_4062.json?key=TEST",
		"arrivals-and-departures-for-location": arrivalsForLocationURL(arrivalsForLocationCenter),
		"trip-details":                         "/api/where/trip-details/25_" + agencylessTripID + ".json?key=TEST",
		"trips-for-route":                      "/api/where/trips-for-route/25_154.json?key=TEST",
		"arrival-and-departure-for-stop": fmt.Sprintf("/api/where/arrival-and-departure-for-stop/25_4062.json?key=TEST&tripId=25_%s&serviceDate=%d",
			agencylessTripID, servicedate.Of(arrivalsTestClock).Midnight(arrivalsTestClock.Location()).UnixMilli()),
		"trip-for-vehicle":    "/api/where/trip-for-vehicle/25_agencyless-vehicle.json?key=TEST",
		"vehicles-for-agency": "/api/where/vehicles-for-agency/25.json?key=TEST",
		"trips-for-location":  "/api/where/trips-for-location.json?key=TEST&lat=40.539367&lon=-122.34952&latSpan=0.5&lonSpan=0.5",
	}
}

// TestSituationAgencyFallbackReadOnlyWhenNeeded makes every first agency read
// fail. An alert that names agency 25 has a complete situation ID, so its
// route-only selector never needs that read: the feed names the route's agency, or
// the agency list loaded with the references gives the fallback.
func TestSituationAgencyFallbackReadOnlyWhenNeeded(t *testing.T) {
	tests := []struct {
		name       string
		extraRoute string
		query      string
	}{
		{name: "entity in the feed", extraRoute: "154"},
		{name: "unknown entity", extraRoute: "missing-route"},
		{name: "unknown entity not serialized", extraRoute: "missing-route", query: "&includeReferences=false"},
	}
	for _, tt := range tests {
		for name, endpoint := range situationEndpoints("25_known") {
			// The situation is the entry there, not a reference.
			if name == "situation" && tt.query != "" {
				continue
			}
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
				agency, route := "25", "154"
				api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
					ID: "known",
					InformedEntities: []gtfs.AlertInformedEntity{
						{AgencyID: &agency}, {RouteID: &route}, {RouteID: &tt.extraRoute},
					},
				})
				api.GtfsManager.MockAddVehicle("agencyless-vehicle", agencylessTripID, "154")
				db := swapInFirstAgencyDB(t, api)
				db.fail = true

				resp, model := callAPIHandler[models.ResponseModel](t, api, endpoint+tt.query)

				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, http.StatusOK, model.Code)
				assert.Zero(t, db.reads)
			})
		}
	}
}

// TestSituationReferencesReuseLoadedAgencyList checks that building references
// qualifies an unknown entity with the first agency of the list it loads, and
// keeps a value the request resolved earlier.
func TestSituationReferencesReuseLoadedAgencyList(t *testing.T) {
	api := createTestApi(t)
	db := swapInFirstAgencyDB(t, api)
	explicit, route := "explicit", "missing-route"
	alerts := []internalgtfs.FeedAlert{{Alert: gtfs.Alert{ID: "x", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &explicit}, {RouteID: &route}}}}}

	for want, fallback := range map[string]*situationAgencyFallback{
		"25_missing-route":      api.newSituationAgencyFallback(),
		"earlier_missing-route": resolvedAgencyFallback("earlier"),
	} {
		situations := api.BuildSituationReferences(t.Context(), fallback, alerts)
		require.Len(t, situations, 1)
		require.Len(t, situations[0].AllAffects, 2)
		assert.Equal(t, want, situations[0].AllAffects[1].RouteID)
		assert.NoError(t, fallback.err())
	}
	assert.Zero(t, db.reads)
}

// TestSituationIgnoresUnrelatedAgencylessAlerts checks that alerts which can't
// have the requested ID don't make the request depend on the fallback.
func TestSituationIgnoresUnrelatedAgencylessAlerts(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	addAgencylessStopAlerts(api)
	agency := "25"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               "known",
		InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency}},
	})
	db := swapInFirstAgencyDB(t, api)
	db.fail = true

	for id, wantStatus := range map[string]int{"25_known": http.StatusOK, "25_absent": http.StatusNotFound} {
		resp, _ := callAPIHandler[models.ResponseModel](t, api, "/api/where/situation/"+id+".json?key=TEST")
		assert.Equal(t, wantStatus, resp.StatusCode, id)
	}
	assert.Zero(t, db.reads)
}

// TestSituationSharedByAgencylessAlertListedOnce checks that an alert with no
// agency and one naming the first static agency, which share a situation ID, give
// an entry that ID once.
func TestSituationSharedByAgencylessAlertListedOnce(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	agency, stop := "25", "4062"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{ID: "shared", InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stop}}})
	api.GtfsManager.MockAddAlert("feed-1", gtfs.Alert{ID: "shared", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency, StopID: &stop}}})

	alerts := api.GtfsManager.GetAlertsForStop(stop, "")
	require.Len(t, alerts, 2, "the manager can't tell that the two share an ID")

	refs := api.newSituationAgencyFallback().refs(t.Context(), alerts)
	assert.Equal(t, []string{"25_shared"}, situationIDsFromRefs(refs))
}
