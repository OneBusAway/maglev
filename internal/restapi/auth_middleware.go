package restapi

import (
	"crypto/subtle"
	"net/http"

	"maglev.onebusaway.org/internal/app"
)

// varyByAPIKey tells caches that the response depends on the X-API-Key header,
// so one stored for a valid key is not served to a request with another key.
// It must run before the key check, so that 401 responses carry it too.
func varyByAPIKey(w http.ResponseWriter) {
	w.Header().Add("Vary", app.APIKeyHeader)
}

func (api *RestAPI) validateProtectedAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		varyByAPIKey(w)
		if !isProtectedAPIKey(app.APIKeyFromRequest(r), api.Config.ProtectedApiKeys) {
			api.invalidAPIKeyResponse(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isProtectedAPIKey(key string, validKeys []string) bool {
	if key == "" {
		return false
	}
	for _, k := range validKeys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(k)) == 1 {
			return true
		}
	}
	return false
}
