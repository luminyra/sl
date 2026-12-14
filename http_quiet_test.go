package sl_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/luminyra/sl"
)

// A quiet middleware writes the requests that warn or fail, and no others.
func TestHTTPMiddlewareQuiet(t *testing.T) {
	for _, level := range []struct {
		name    string
		of      func(int) slog.Level
		written map[int]bool
	}{
		{"status", nil, map[int]bool{200: false, 404: true, 500: true}},
		{"server error", sl.ServerErrorLevel, map[int]bool{200: false, 404: false, 500: true}},
	} {
		var out bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
		h := sl.HTTPMiddleware(logger, sl.HTTPConfig{Level: level.of, Quiet: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status, _ := strconv.Atoi(r.URL.Query().Get("status"))
			w.WriteHeader(status)
		}))
		for status, want := range level.written {
			out.Reset()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?status="+strconv.Itoa(status), nil))
			if got := strings.Contains(out.String(), "http request"); got != want {
				t.Errorf("%s level, status %d: written %v", level.name, status, got)
			}
		}
	}
}
