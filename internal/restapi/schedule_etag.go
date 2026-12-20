package restapi

import (
	"net/http"
	"strings"
	"time"

	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// etagFor wraps handler in the ETag middleware using getETag as the validator.
func etagFor(api *RestAPI, getETag func(*http.Request) string, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	wrapped := ETagMiddleware(getETag)(http.HandlerFunc(handler))
	return func(w http.ResponseWriter, r *http.Request) {
		wrapped.ServeHTTP(w, r)
	}
}

// etagSchedule is etagStatic for the schedule endpoints. Their validator also
// carries the service day the request resolves to, so a conditional request for
// a different date gets that date's schedule rather than a 304.
func etagSchedule(api *RestAPI, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return etagFor(api, api.scheduleETag, handler)
}

// etagStopsForRoute is etagStatic for stops-for-route. Its response follows the
// service day of the requested time, so that day is part of the validator.
func etagStopsForRoute(api *RestAPI, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return etagFor(api, api.stopsForRouteETag, handler)
}

// scheduleETag returns the validator for a schedule request. The response
// depends on the requested date, not only on the feed, so the date's service day
// is part of the validator. An omitted date resolves to today's service day in
// the agency's timezone, which is what keeps a conditional request made after
// midnight from validating yesterday's schedule (#1514).
func (api *RestAPI) scheduleETag(r *http.Request) string {
	staticETag := api.GtfsManager.GetSystemETag(r.Context())
	if staticETag == "" {
		return staticETag
	}

	dateParam := r.URL.Query().Get("date")
	// An unparseable date is a field error from the handler, so there is no
	// representation to name here.
	if dateParam != "" {
		if err := utils.ValidateServiceDate(dateParam); err != nil {
			return staticETag
		}
	}

	loc, err := api.agencyLocation(r)
	if err != nil {
		return staticETag
	}
	return withServiceDay(staticETag, serviceDayFromQueryDate(dateParam, loc, api.Clock.Now()))
}

// stopsForRouteETag returns the validator for stops-for-route. With no time the
// handler returns stops across all service dates, so the static ETag is already
// the whole story. With a time, the response is filtered to that service day.
func (api *RestAPI) stopsForRouteETag(r *http.Request) string {
	if api.GtfsManager == nil {
		return ""
	}
	staticETag := api.GtfsManager.GetSystemETag(r.Context())
	timeParam := r.URL.Query().Get("time")
	if staticETag == "" || timeParam == "" {
		return staticETag
	}

	loc, err := api.agencyLocation(r)
	if err != nil {
		return staticETag
	}
	serviceDay, err := utils.ParseServiceDate(timeParam, loc)
	if err != nil {
		// The handler rejects a time it cannot parse; nothing to name here.
		return staticETag
	}
	return withServiceDay(staticETag, serviceDay)
}

// withServiceDay appends day to the static feed ETag. The static ETag is a
// quoted string, so the day goes inside the quotes.
func withServiceDay(staticETag string, day servicedate.Date) string {
	return strings.TrimSuffix(staticETag, `"`) + "-" + day.String() + `"`
}

// agencyLocation returns the timezone of the agency named by the request's ID.
func (api *RestAPI) agencyLocation(r *http.Request) (*time.Location, error) {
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
