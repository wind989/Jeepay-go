package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetricsRequiresAdmin(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts := Options{Metrics: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
	for _, tc := range []struct {
		token   string
		options Options
		want    int
	}{
		{"", opts, 401}, {"channel", opts, 401}, {"admin", opts, 200}, {"admin", Options{}, 404},
	} {
		h := NewGateway(nil, "admin", "channel", logger, tc.options)
		req := httptest.NewRequest("GET", "/metrics", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("metrics status %d, want %d", w.Code, tc.want)
		}
	}
}
