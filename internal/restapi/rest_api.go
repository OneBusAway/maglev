package restapi

import (
	"time"

	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/tripstatus"
)

type RestAPI struct {
	*app.Application
	rateLimiter *RateLimitMiddleware
}

// NewRestAPI creates a new RestAPI instance with initialized rate limiter
func NewRestAPI(app *app.Application) *RestAPI {
	return &RestAPI{
		Application: app,
		rateLimiter: NewRateLimitMiddleware(app.Config.RateLimit, time.Second, app.Config.ExemptApiKeys, app.Clock),
	}
}

// Shutdown gracefully stops the RestAPI resources
func (api *RestAPI) Shutdown() {}

// trips returns a new Trips, which must only be used for one request.
func (api *RestAPI) trips() *tripstatus.Trips {
	return tripstatus.NewTrips(api.GtfsManager, api.Clock)
}

// references returns the builder of the references that a response carries.
func (api *RestAPI) references() *reference.Builder {
	return reference.NewBuilder(api.GtfsManager, api.DirectionCalculator)
}
