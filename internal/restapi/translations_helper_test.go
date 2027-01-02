package restapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
)

const (
	translationAgencyID = "tr-agency"
	translationRouteID  = "tr-route"
	translationTripID   = "tr-trip"
	translationStop1ID  = "tr-stop-1"
	translationStop2ID  = "tr-stop-2"
	translationParentID = "tr-parent"
)

func basicTranslationsFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			translationAgencyID + ",Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			translationRouteID + "," + translationAgencyID + ",TR,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tr-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
			translationParentID + ",Central Station Hub,37.7749,-122.4194,1,\n" +
			translationStop1ID + ",Central Station,37.7749,-122.4194,0," + translationParentID + "\n" +
			translationStop2ID + ",West Station,37.7849,-122.4094,0,\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign\n" +
			translationRouteID + ",tr-svc," + translationTripID + ",Downtown\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			translationTripID + ",10:00:00,10:00:00," + translationStop1ID + ",1\n" +
			translationTripID + ",10:10:00,10:10:00," + translationStop2ID + ",2\n",
		"translations.txt": "table_name,field_name,record_id,record_sub_id,field_value,language,translation\n" +
			"stops,stop_name," + translationParentID + ",,,nl,Centraal Station Hub\n" +
			"stops,stop_name," + translationStop1ID + ",,,fr,Gare Centrale\n" +
			"stops,stop_name," + translationStop1ID + ",,,fr-CA,Gare Centrale CA\n" +
			"stops,stop_name," + translationStop1ID + ",,,nl,Centraal Station\n" +
			"stops,stop_name,,,West Station,fr,Gare Ouest\n" +
			"stops,stop_name,,,Central Station,fr,Should Not Win\n",
	}
}

func TestTranslate(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.RealClock{},
		"translations-helper.zip", basicTranslationsFiles())
	defer api.Shutdown()

	tests := []struct {
		name           string
		queryLang      string
		acceptLanguage string
		noTranslators  bool
		wantCalled     bool
		wantLang       string
	}{
		{
			name:       "no language requested skips translators",
			wantCalled: false,
		},
		{
			name:          "no translators provided still sets Vary header",
			queryLang:     "nl",
			noTranslators: true,
			wantCalled:    false,
		},
		{
			name:       "lang query param exact match",
			queryLang:  "nl",
			wantCalled: true,
			wantLang:   "nl",
		},
		{
			name:           "Accept-Language exact match",
			acceptLanguage: "fr",
			wantCalled:     true,
			wantLang:       "fr",
		},
		{
			name:           "lang query param overrides Accept-Language",
			queryLang:      "nl",
			acceptLanguage: "fr",
			wantCalled:     true,
			wantLang:       "nl",
		},
		{
			name:           "regional tag exact match",
			acceptLanguage: "fr-ca,fr;q=0.9",
			wantCalled:     true,
			wantLang:       "fr-ca",
		},
		{
			name:           "regional tag falls back to base language",
			acceptLanguage: "fr-be,en;q=0.8",
			wantCalled:     true,
			wantLang:       "fr",
		},
		{
			name:           "skips unavailable language and picks next match",
			acceptLanguage: "es,fr;q=0.8",
			wantCalled:     true,
			wantLang:       "fr",
		},
		{
			name:           "unavailable language does not call translators",
			acceptLanguage: "de",
			wantCalled:     false,
		},
		{
			name:           "malformed Accept-Language does not call translators",
			acceptLanguage: ";;;invalid;;;",
			wantCalled:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			url := "/test"
			if tc.queryLang != "" {
				url += "?lang=" + tc.queryLang
			}

			req := httptest.NewRequest(http.MethodGet, url, nil)
			if tc.acceptLanguage != "" {
				req.Header.Set("Accept-Language", tc.acceptLanguage)
			}
			rec := httptest.NewRecorder()

			var called bool
			var gotLang string
			var gotCache *gtfs.TranslationCache
			spy := func(lang string, cache *gtfs.TranslationCache) {
				called = true
				gotLang = lang
				gotCache = cache
			}

			if tc.noTranslators {
				api.translate(rec, req)
			} else {
				api.translate(rec, req, spy)
			}

			assert.Contains(t, rec.Header().Values("Vary"), "Accept-Language")
			assert.Equal(t, tc.wantCalled, called)
			if tc.wantCalled {
				assert.Equal(t, tc.wantLang, gotLang)
				assert.NotNil(t, gotCache)
			}
		})
	}
}

func TestTranslateStops(t *testing.T) {
	cache := &gtfs.TranslationCache{
		IDCache: map[gtfs.TranslationIDKey]map[string]string{
			{TableName: "stops", RecordID: "s1", SubID: "", Language: "fr"}: {
				"stop_name":     "Gare Centrale",
				"tts_stop_name": "Gare Centrale TTS",
			},
		},
		ValueCache: map[gtfs.TranslationValKey]map[string]string{
			{TableName: "stops", FieldValue: "Central Station", Language: "fr"}: {
				"stop_name": "Should Not Win",
			},
			{TableName: "stops", FieldValue: "West Station", Language: "fr"}: {
				"stop_name": "Gare Ouest",
			},
		},
		Languages: map[string]struct{}{"fr": {}},
	}

	stop1 := &models.Stop{ID: "s1", Name: "Central Station", TTSStopName: ""}
	stop2 := &models.Stop{ID: "s2", Name: "West Station", TTSStopName: ""}
	stop3 := &models.Stop{ID: "s3", Name: "Untranslated Station", TTSStopName: ""}
	stop4 := &models.Stop{ID: "agency_s1", Name: "Central Station", TTSStopName: ""}

	stops := []*models.Stop{nil, stop1, stop2, stop3, stop4}

	translateStops(stops)("fr", cache)

	// record_id overrides field_value and populates empty tts_stop_name
	assert.Equal(t, "Gare Centrale", stop1.Name)
	assert.Equal(t, "Gare Centrale TTS", stop1.TTSStopName)

	// field_value fallback works when no record_id entry exists
	assert.Equal(t, "Gare Ouest", stop2.Name)
	assert.Empty(t, stop2.TTSStopName)

	// no matching translation leaves original text untouched
	assert.Equal(t, "Untranslated Station", stop3.Name)
	assert.Empty(t, stop3.TTSStopName)

	// combined ID extracts raw record_id for IDCache lookup
	assert.Equal(t, "Gare Centrale", stop4.Name)
	assert.Equal(t, "Gare Centrale TTS", stop4.TTSStopName)
}
