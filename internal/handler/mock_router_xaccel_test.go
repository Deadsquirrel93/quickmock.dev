package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Deadsquirrel93/quickmock.dev/internal/model"
)

// nginx in front of the app acts on X-Accel-* response headers: a mock that
// sets X-Accel-Redirect: /admin/ made nginx serve an internal page under the
// mock URL. Rows stored before the create-time filter must not leak them either.
func TestServeDropsXAccelHeaders(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	m := &model.Mock{
		Slug:           "xaccel",
		Method:         model.MethodGET,
		ResponseStatus: 200,
		ResponseBody:   "ok",
		ContentType:    "text/plain",
		ResponseHeaders: map[string]string{
			"X-Accel-RedirecT":   "/admin/",
			"x-accel-limit-rate": "1",
			"X-Test":             "yes",
		},
		ExpiresAt: &expires,
	}
	h := servingRouter(t, m, "https://quickmock.dev")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, withSlug(httptest.NewRequest(http.MethodGet, "/m/xaccel", nil), "xaccel"))

	for _, name := range []string{"X-Accel-Redirect", "X-Accel-Limit-Rate"} {
		if got := w.Header().Get(name); got != "" {
			t.Errorf("%s = %q, want it dropped", name, got)
		}
	}
	if w.Header().Get("X-Test") != "yes" {
		t.Errorf("custom header lost: %v", w.Header())
	}
}
