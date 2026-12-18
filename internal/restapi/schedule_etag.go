package restapi

import (
	"net/http"
	"strings"
	"time"

	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// etagSchedule is etagStatic for the schedule endpoints. Their validator also
// carries the agency-local service day (resolved from date, or today when date
// is omitted), so a conditional request for a different date or after midnight
// does not return a stale 304.
func etagSchedule(api *RestAPI, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	wrapped := ETagMiddleware(api.scheduleETag)(http.HandlerFunc(handler))
	return func(w http.ResponseWriter, r *http.Request) {
		wrapped.ServeHTTP(w, r)
	}
}

// etagStopsForRoute is etagStatic for stops-for-route. When time is supplied,
// the validator carries the resolved agency-local service day because the
// response is filtered to routes/stops active on that date.
func etagStopsForRoute(api *RestAPI, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	wrapped := ETagMiddleware(api.stopsForRouteETag)(http.HandlerFunc(handler))
	return func(w http.ResponseWriter, r *http.Request) {
		wrapped.ServeHTTP(w, r)
	}
}

// scheduleETag returns the validator for a schedule request, incorporating the
// resolved agency-local service day (from date if given, or today if omitted).
func (api *RestAPI) scheduleETag(r *http.Request) string {
	return api.serviceDayETag(r, r.URL.Query().Get("date"), true)
}

// stopsForRouteETag returns the validator for stops-for-route. When time is
// omitted, the response spans all service dates and keeps the static ETag.
func (api *RestAPI) stopsForRouteETag(r *http.Request) string {
	return api.serviceDayETag(r, r.URL.Query().Get("time"), false)
}

func (api *RestAPI) serviceDayETag(r *http.Request, rawDate string, defaultToToday bool) string {
	if api.GtfsManager == nil {
		return ""
	}
	staticETag := api.GtfsManager.GetSystemETag(r.Context())
	if staticETag == "" {
		return ""
	}
	if rawDate == "" && !defaultToToday {
		return staticETag
	}

	loc, err := api.agencyLocationForRequest(r)
	if err != nil {
		return staticETag
	}

	var sd servicedate.Date
	if rawDate == "" {
		sd = servicedate.FromInstant(api.Clock.Now(), loc)
	} else {
		sd, err = utils.ParseServiceDate(rawDate, loc)
		if err != nil {
			// Skip ETag matching so invalid date/time parameters reach the handler's 400 validation.
			return ""
		}
	}

	// The static ETag is a quoted string, so the day goes inside the quotes.
	return strings.TrimSuffix(staticETag, `"`) + "-" + sd.String() + `"`
}

// agencyLocationForRequest returns the timezone location of the agency named by
// the request's ID.
func (api *RestAPI) agencyLocationForRequest(r *http.Request) (*time.Location, error) {
	agencyID, err := utils.ExtractAgencyID(utils.ExtractIDFromParams(r))
	if err != nil {
		return nil, err
	}
	agency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(r.Context(), agencyID)
	if err != nil {
		return nil, err
	}
	return loadAgencyLocation(agency.ID, agency.Timezone)
}
