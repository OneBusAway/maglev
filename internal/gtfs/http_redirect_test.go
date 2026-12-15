package gtfs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSameHTTPOrigin(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{
			name: "implicit and explicit HTTPS default port",
			a:    "https://feeds.example.test/feed",
			b:    "https://feeds.example.test:443/redirected-feed",
			want: true,
		},
		{
			name: "implicit and explicit HTTP default port",
			a:    "http://feeds.example.test/feed",
			b:    "http://feeds.example.test:80/redirected-feed",
			want: true,
		},
		{
			name: "scheme changes",
			a:    "https://feeds.example.test/feed",
			b:    "http://feeds.example.test/feed",
		},
		{
			name: "port changes",
			a:    "https://feeds.example.test:443/feed",
			b:    "https://feeds.example.test:8443/feed",
		},
		{
			name: "hostname changes",
			a:    "https://feeds.example.test/feed",
			b:    "https://cdn.example.test/feed",
		},
		{
			name: "hostname comparison is case insensitive",
			a:    "https://FEEDS.example.test/feed",
			b:    "https://feeds.example.test/feed",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := url.Parse(tt.a)
			require.NoError(t, err)
			b, err := url.Parse(tt.b)
			require.NoError(t, err)

			assert.Equal(t, tt.want, sameHTTPOrigin(a, b))
		})
	}
}

func TestClientWithOriginScopedHeadersPreservesHeadersForSameOriginRedirect(t *testing.T) {
	const secret = "same-origin-secret"
	receivedHeader := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/feed", http.StatusFound)
			return
		}
		receivedHeader <- r.Header.Get("X-Feed-Token")
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodGet, server.URL+"/start", nil)
	require.NoError(t, err)
	req.Header.Set("X-Feed-Token", secret)

	client := clientWithOriginScopedHeaders(http.DefaultClient, []string{"X-Feed-Token"})
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, secret, <-receivedHeader)
}

func TestClientWithOriginScopedHeadersStripsHeadersAcrossMultiHopRedirects(t *testing.T) {
	const secret = "multi-hop-secret"
	sourceHeader := make(chan string, 1)
	firstRedirectHeader := make(chan string, 1)
	secondRedirectHeader := make(chan string, 1)

	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondRedirectHeader <- r.Header.Get("X-Feed-Token")
		_, _ = io.WriteString(w, "ok")
	}))
	defer final.Close()

	middle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstRedirectHeader <- r.Header.Get("X-Feed-Token")
		http.Redirect(w, r, final.URL+"/feed", http.StatusFound)
	}))
	defer middle.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceHeader <- r.Header.Get("X-Feed-Token")
		http.Redirect(w, r, middle.URL+"/redirect", http.StatusFound)
	}))
	defer source.Close()

	req, err := http.NewRequest(http.MethodGet, source.URL+"/start", nil)
	require.NoError(t, err)
	req.Header.Set("X-Feed-Token", secret)

	client := clientWithOriginScopedHeaders(http.DefaultClient, []string{"X-Feed-Token"})
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, secret, <-sourceHeader)
	assert.Empty(t, <-firstRedirectHeader)
	assert.Empty(t, <-secondRedirectHeader)
}
