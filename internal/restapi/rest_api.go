package restapi

import (
	"time"

	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/tripdetails"
)

type RestAPI struct {
	*app.Application
	TripDetails *tripdetails.Assembler
	rateLimiter *RateLimitMiddleware
}

// NewRestAPI creates a new RestAPI instance with initialized rate limiter
func NewRestAPI(app *app.Application) *RestAPI {
	return &RestAPI{
		Application: app,
		TripDetails: tripdetails.NewAssembler(app.GtfsManager, app.DirectionCalculator, app.Clock),
		rateLimiter: NewRateLimitMiddleware(app.Config.RateLimit, time.Second, app.Config.ExemptApiKeys, app.Clock),
	}
}

// Shutdown gracefully stops the RestAPI resources
func (api *RestAPI) Shutdown() {}

// newReferences returns an empty collector for one response's references.
func (api *RestAPI) newReferences() *reference.Collector {
	return reference.NewCollector(api.GtfsManager, api.DirectionCalculator)
}

// references returns a builder for the stop, route and agency references a
// response carries.
func (api *RestAPI) references() *reference.Builder {
	return reference.NewBuilder(api.GtfsManager, api.DirectionCalculator)
}
