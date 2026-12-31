package handler

import (
	"io"
	"log/slog"
	"testing"
)

// Rows stored before the create-time check existed are re-checked on serve.
func TestServeDropsUnsafeRedirectHeaders(t *testing.T) {
	h := &MockRouter{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range []struct {
		key, value string
		want       bool
	}{
		{"Location", "/m/abc123", true},
		{"location", "https://example.com/", false},
		{"Refresh", "0; url=/m/abc123", true},
		{"refresh", "0; url=http://2852039166/", false},
		{"X-Next", "https://example.com/", true},
	} {
		if got := h.allowResponseHeader("slug", tc.key, tc.value); got != tc.want {
			t.Errorf("%s: %q served = %v, want %v", tc.key, tc.value, got, tc.want)
		}
	}
}
