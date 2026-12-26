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
		TripDetails: tripdetails.NewAssembler(app.GtfsManager, reference.NewBuilder(app.GtfsManager, app.DirectionCalculator), app.Clock),
		rateLimiter: NewRateLimitMiddleware(app.Config.RateLimit, time.Second, app.Config.ExemptApiKeys, app.Clock),
	}
}

// Shutdown gracefully stops the RestAPI resources
func (api *RestAPI) Shutdown() {}

// references returns the builder of the references that a response carries.
func (api *RestAPI) references() *reference.Builder {
	return reference.NewBuilder(api.GtfsManager, api.DirectionCalculator)
}
