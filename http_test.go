package sl

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveHTTP(t *testing.T, cfg HTTPConfig, h http.HandlerFunc, target string, header http.Header) string {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	req := httptest.NewRequest(http.MethodGet, target, nil)
	maps.Copy(req.Header, header)
	HTTPMiddleware(logger, cfg)(h).ServeHTTP(httptest.NewRecorder(), req)
	return buf.String()
}

func TestHTTPLogsRequest(t *testing.T) {
	out := serveHTTP(t, HTTPConfig{RequestIDHeader: "X-Request-Id"}, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("hello"))
	}, "/users?id=1", http.Header{"X-Request-Id": {"req-1"}})

	for _, want := range []string{
		"level=INFO", `msg="http request"`, "request.method=GET", "request.path=/users",
		`request.query="id=1"`, "request.id=req-1", "response.status=200", "response.bytes=5", "response.latency=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}

func TestHTTPClientIP(t *testing.T) {
	ok := func(http.ResponseWriter, *http.Request) {}
	// httptest requests come from 192.0.2.1:1234.
	if out := serveHTTP(t, HTTPConfig{}, ok, "/", nil); !strings.Contains(out, "request.ip=192.0.2.1 ") {
		t.Errorf("default ip: %q", out)
	}
	cfg := HTTPConfig{ClientIP: func(r *http.Request) string { return r.Header.Get("X-Real-Ip") }}
	if out := serveHTTP(t, cfg, ok, "/", http.Header{"X-Real-Ip": {"203.0.113.9"}}); !strings.Contains(out, "request.ip=203.0.113.9 ") {
		t.Errorf("custom ip: %q", out)
	}
	if got := remoteHost(&http.Request{RemoteAddr: "@unix"}); got != "@unix" {
		t.Errorf("remoteHost without port = %q", got)
	}
}

func TestHTTPRedactsSecretQuery(t *testing.T) {
	ok := func(http.ResponseWriter, *http.Request) {}
	out := serveHTTP(t, HTTPConfig{}, ok, "/ws?room=1&Access_Token=abc&token=&page=2&client%5Fsecret=s&code", nil)
	if want := `request.query="room=1&Access_Token=*******&token=&page=2&client%5Fsecret=*******&code"`; !strings.Contains(out, want) {
		t.Fatalf("missing %q in %q", want, out)
	}
	for _, tt := range []struct{ query, expected string }{
		{"id=1&page=2", "id=1&page=2"},
		{"token=a", "token=*******"},
		{"a=1&token=b", "a=1&token=*******"},
		{"token=a&token=b", "token=*******&token=*******"},
		{"bad%zz=1&password=x", "bad%zz=1&password=*******"},
		{"&&password=x&", "&&password=*******&"},
	} {
		secrets := map[string]struct{}{"token": {}, "password": {}}
		if got := redactQuery(secrets, tt.query); got != tt.expected {
			t.Errorf("redactQuery(%q) = %q, expected %q", tt.query, got, tt.expected)
		}
	}
}

func TestHTTPOmitsEmptyQuery(t *testing.T) {
	if out := serveHTTP(t, HTTPConfig{}, func(http.ResponseWriter, *http.Request) {}, "/users", nil); strings.Contains(out, "request.query") {
		t.Fatalf("empty query logged: %q", out)
	}
}

func TestAddRequestAttrs(t *testing.T) {
	out := serveHTTP(t, HTTPConfig{}, func(_ http.ResponseWriter, r *http.Request) {
		if !AddRequestAttrs(r.Context(), slog.String("app.id", "a1")) {
			t.Error("AddRequestAttrs = false inside a logged request")
		}
		AddRequestAttrs(r.Context(), slog.Int("n", 2))
	}, "/", nil)
	if !strings.Contains(out, `msg="http request" app.id=a1 n=2 request.method=GET`) {
		t.Fatalf("output = %q", out)
	}
	if AddRequestAttrs(t.Context(), slog.String("k", "v")) {
		t.Fatal("AddRequestAttrs = true outside a request")
	}
}

func TestHTTPLevelByStatus(t *testing.T) {
	for status, level := range map[int]string{
		http.StatusNoContent:           "level=INFO",
		http.StatusNotFound:            "level=WARN",
		http.StatusInternalServerError: "level=ERROR",
	} {
		out := serveHTTP(t, HTTPConfig{}, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}, "/", nil)
		if !strings.Contains(out, level) {
			t.Errorf("status %d: %q", status, out)
		}
	}
}

func TestHTTPInformationalStatusIgnored(t *testing.T) {
	out := serveHTTP(t, HTTPConfig{}, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
	}, "/", nil)
	if !strings.Contains(out, "response.status=201") {
		t.Fatalf("output = %q", out)
	}
}

func TestHTTPSkip(t *testing.T) {
	cfg := HTTPConfig{}
	cfg.Skip = func(r *http.Request) bool { return r.URL.Path == "/healthz" }
	if out := serveHTTP(t, cfg, func(http.ResponseWriter, *http.Request) {}, "/healthz", nil); out != "" {
		t.Fatalf("skipped request logged: %q", out)
	}
}

func TestHTTPResponseControllerAndFlusher(t *testing.T) {
	serveHTTP(t, HTTPConfig{}, func(w http.ResponseWriter, _ *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("writer does not implement http.Flusher")
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush = %v", err)
		}
	}, "/", nil)
}

func TestHTTPCustomLevel(t *testing.T) {
	cfg := HTTPConfig{Level: func(status int) slog.Level {
		if status == http.StatusNotFound {
			return slog.LevelDebug // 404s are expected for this service
		}
		return StatusLevel(status)
	}}
	out := serveHTTP(t, cfg, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}, "/", nil)
	if !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "response.status=404") {
		t.Fatalf("output = %q", out)
	}
}

func TestHTTPZeroConfigOmitsRequestID(t *testing.T) {
	out := serveHTTP(t, HTTPConfig{}, func(http.ResponseWriter, *http.Request) {}, "/", http.Header{"X-Request-Id": {"req-1"}})
	if strings.Contains(out, "request.id") {
		t.Fatalf("request id logged without RequestIDHeader: %q", out)
	}
}

func TestHTTPUnwrap(t *testing.T) {
	rec := httptest.NewRecorder()
	h := HTTPMiddleware(slog.New(slog.DiscardHandler), HTTPConfig{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok || u.Unwrap() != rec {
			t.Error("Unwrap must return the underlying writer")
		}
	}))
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
}

func BenchmarkHTTPMiddleware(b *testing.B) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	req := httptest.NewRequest(http.MethodGet, "/users/42?x=1", nil)
	b.Run("bare", func(b *testing.B) {
		for b.Loop() {
			ok.ServeHTTP(httptest.NewRecorder(), req)
		}
	})
	b.Run("level disabled", func(b *testing.B) {
		logger := slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
		h := HTTPMiddleware(logger, HTTPConfig{})(ok)
		for b.Loop() {
			h.ServeHTTP(httptest.NewRecorder(), req)
		}
	})
	b.Run("HTTPMiddleware", func(b *testing.B) {
		h := HTTPMiddleware(slog.New(slog.NewJSONHandler(io.Discard, nil)), HTTPConfig{})(ok)
		for b.Loop() {
			h.ServeHTTP(httptest.NewRecorder(), req)
		}
	})
}

func TestHTTPRequestContextKeepsParent(t *testing.T) {
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "v"))
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	h := HTTPMiddleware(slog.New(slog.DiscardHandler), HTTPConfig{})(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Context().Value(key{}) != "v" {
			t.Error("parent value lost")
		}
		child, stop := context.WithCancel(r.Context())
		defer stop()
		cancel()
		<-child.Done() // cancellation of the request reaches derived contexts
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)
}

// Middleware outside, such as tracing, reads the pattern that a ServeMux
// inside matched, though the mux saw a copy of the request.
func TestHTTPPatternReachesOuterMiddleware(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(http.ResponseWriter, *http.Request) {})
	logged := HTTPMiddleware(slog.New(slog.DiscardHandler), HTTPConfig{})(mux)
	req := httptest.NewRequest(http.MethodGet, "/users/7", nil)
	logged.ServeHTTP(httptest.NewRecorder(), req)
	if req.Pattern != "GET /users/{id}" {
		t.Fatalf("pattern = %q", req.Pattern)
	}
}

func TestServerErrorLevel(t *testing.T) {
	for status, want := range map[int]slog.Level{200: slog.LevelInfo, 401: slog.LevelInfo, 429: slog.LevelInfo, 500: slog.LevelError, 503: slog.LevelError} {
		if got := ServerErrorLevel(status); got != want {
			t.Errorf("ServerErrorLevel(%d) = %v, want %v", status, got, want)
		}
	}
}
