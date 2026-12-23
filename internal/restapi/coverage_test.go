package restapi

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/clock"
)

func TestResponseHelpersCoverage(t *testing.T) {
	// We must inject the MockClock inside the embedded Application struct
	// so models.ResponseCurrentTime doesn't panic
	api := &RestAPI{
		Application: &app.Application{
			Clock: clock.NewMockClock(time.Now()),
		},
	}

	// The functions require a dummy request object
	req := httptest.NewRequest("GET", "/", nil)

	w := httptest.NewRecorder()
	api.sendNull(w, req)
	assert.Equal(t, 200, w.Code)

	w2 := httptest.NewRecorder()
	api.sendNotFound(w2, req)
	assert.Equal(t, 404, w2.Code)

	w3 := httptest.NewRecorder()
	api.sendUnauthorized(w3, req)
	assert.Equal(t, 401, w3.Code)

	w4 := httptest.NewRecorder()
	api.sendError(w4, req, 500, "error")
	assert.Equal(t, 500, w4.Code)
}
