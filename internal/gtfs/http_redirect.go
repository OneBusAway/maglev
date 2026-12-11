package gtfs

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const maxFeedRedirects = 10

// clientWithOriginScopedHeaders returns a request-scoped HTTP client that
// removes configured feed headers before following a redirect outside the
// original request's origin. The base client and its transport are not mutated
// or copied, so callers can safely share the base client between goroutines.
//
// Go rebuilds each redirected request from the initial request's headers. The
// policy therefore compares every redirect target with via[0], rather than
// only comparing it with the immediately preceding hop.
func clientWithOriginScopedHeaders(base *http.Client, headerNames []string) *http.Client {
	checkRedirect := base.CheckRedirect

	return &http.Client{
		Transport: base.Transport,
		Jar:       base.Jar,
		Timeout:   base.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// CheckRedirect replaces net/http's default policy, so preserve its
			// ten-redirect limit explicitly.
			if len(via) >= maxFeedRedirects {
				return errors.New("stopped after 10 redirects")
			}

			if len(via) > 0 && !sameHTTPOrigin(via[0].URL, req.URL) {
				for _, name := range headerNames {
					req.Header.Del(name)
				}
			}

			if checkRedirect != nil {
				return checkRedirect(req, via)
			}
			return nil
		},
	}
}

// sameHTTPOrigin reports whether two URLs have the same scheme, hostname, and
// effective port. A scheme or port change is cross-origin even when the host
// name is unchanged.
func sameHTTPOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}

	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectiveHTTPPort(a) == effectiveHTTPPort(b)
}

func effectiveHTTPPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		if numericPort, err := strconv.Atoi(port); err == nil {
			return strconv.Itoa(numericPort)
		}
		return port
	}

	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}
