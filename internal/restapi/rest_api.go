package restapi

import (
	"time"

	"maglev.onebusaway.org/internal/app"
)

type RestAPI struct {
	*app.Application
	rateLimiter *RateLimitMiddleware
	// blockLayouts is shared by every request of this API.
	blockLayouts blockLayoutCache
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
