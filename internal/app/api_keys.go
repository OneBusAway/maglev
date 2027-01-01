package app

import (
	"crypto/subtle"
	"net/http"
)

// APIKeyHeader is the request header that can carry the API key instead of the
// key query parameter.
const APIKeyHeader = "X-API-Key"

// APIKeyFromRequest returns the API key sent with the request, or "" if there
// is none. The key query parameter wins over the X-API-Key header. An empty
// parameter counts as not sent.
func APIKeyFromRequest(r *http.Request) string {
	if key := r.URL.Query().Get("key"); key != "" {
		return key
	}
	return r.Header.Get(APIKeyHeader)
}

func (app *Application) RequestHasInvalidAPIKey(r *http.Request) bool {
	return app.IsInvalidAPIKey(APIKeyFromRequest(r))
}

func (app *Application) IsInvalidAPIKey(key string) bool {
	if key == "" {
		return true
	}

	validKeys := app.Config.ApiKeys
	for _, validKey := range validKeys {
		// Use constant-time comparison to prevent timing attacks
		if subtle.ConstantTimeCompare([]byte(key), []byte(validKey)) == 1 {
			return false
		}
	}

	return true
}
