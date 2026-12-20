package sl

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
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

func TestHTTPConfigSecretKeys(t *testing.T) {
	ok := func(http.ResponseWriter, *http.Request) {}
	out := serveHTTP(t, HTTPConfig{SecretKeys: []string{"Login_Hint"}}, ok, "/authorize?login_hint=ada&token=t&state=1", nil)
	if want := `request.query="login_hint=*******&token=*******&state=1"`; !strings.Contains(out, want) {
		t.Fatalf("missing %q in %q", want, out)
	}
	// The keys belong to that middleware alone.
	if out := serveHTTP(t, HTTPConfig{}, ok, "/authorize?login_hint=ada", nil); !strings.Contains(out, `request.query="login_hint=ada"`) {
		t.Fatalf("another middleware masked it: %q", out)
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

func TestHTTPReaderFrom(t *testing.T) {
	out := serveHTTP(t, HTTPConfig{}, func(w http.ResponseWriter, _ *http.Request) {
		rf, ok := w.(io.ReaderFrom)
		if !ok {
			t.Fatal("writer does not implement io.ReaderFrom")
		}
		if n, err := rf.ReadFrom(strings.NewReader("payload")); n != 7 || err != nil {
			t.Errorf("ReadFrom = %d, %v", n, err)
		}
	}, "/", nil)
	for _, want := range []string{"response.status=200", "response.bytes=7"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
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

// recoverOutside stands in for trans.Recover: it recovers the panic and
// reports it with the stack seen at recovery.
func recoverOutside(h http.Handler, got *any, stack *string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			*got = recover()
			*stack = string(debug.Stack())
			if *got != nil && w.(*httptest.ResponseRecorder).Code == http.StatusOK {
				w.WriteHeader(http.StatusInternalServerError)
			}
		}()
		h.ServeHTTP(w, r)
	})
}

//go:noinline
func panickingHandler(w http.ResponseWriter, r *http.Request) {
	AddRequestAttrs(r.Context(), slog.String("user", "alice"))
	panic("boom")
}

func TestHTTPLogsPanicAndRepanics(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/{id}", panickingHandler)
	var got any
	var stack string
	h := recoverOutside(HTTPMiddleware(logger, HTTPConfig{})(mux), &got, &stack)
	req := httptest.NewRequest(http.MethodGet, "/orders/7", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got != "boom" {
		t.Fatalf("recovered %v, want the original panic value", got)
	}
	if !strings.Contains(stack, "panickingHandler") {
		t.Errorf("the recoverer outside lost the original stack:\n%s", stack)
	}
	if req.Pattern != "GET /orders/{id}" {
		t.Errorf("pattern = %q", req.Pattern)
	}
	out := buf.String()
	for _, want := range []string{"level=ERROR", "user=alice", "request.path=/orders/7", "response.status=500", "response.bytes=0", "panic=boom"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}

func TestHTTPPanicAfterStatusKeepsIt(t *testing.T) {
	var got any
	var stack string
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	h := recoverOutside(HTTPMiddleware(logger, HTTPConfig{Level: ServerErrorLevel})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte("par"))
		panic(errors.New("boom"))
	})), &got, &stack)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil))
	if err, ok := got.(error); !ok || err.Error() != "boom" {
		t.Fatalf("recovered %v, want the panic value unchanged", got)
	}
	out := buf.String()
	for _, want := range []string{"level=ERROR", "response.status=202", "response.bytes=3", `panic=boom`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}

func TestHTTPPanicAtDisabledLevelStillRepanics(t *testing.T) {
	var got any
	var stack string
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1}))
	h := recoverOutside(HTTPMiddleware(logger, HTTPConfig{})(http.HandlerFunc(panickingHandler)), &got, &stack)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got != "boom" {
		t.Fatalf("recovered %v", got)
	}
}

func TestHTTPGoexitIsLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	h := HTTPMiddleware(logger, HTTPConfig{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		runtime.Goexit()
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/exit", nil))
	}()
	<-done
	out := buf.String()
	if !strings.Contains(out, "response.status=500") || strings.Contains(out, "panic=") {
		t.Errorf("unexpected record %q", out)
	}
}

func TestHTTPAbortHandler(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   []string
	}{
		{"after a status", http.StatusOK, []string{"level=INFO", "response.status=200", "response.bytes=3", "response.aborted=true"}},
		{"before a status", 0, []string{"level=WARN", "response.status=499", "response.aborted=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got any
			var stack string
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, nil))
			h := recoverOutside(HTTPMiddleware(logger, HTTPConfig{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					w.Write([]byte("par"))
				}
				panic(http.ErrAbortHandler)
			})), &got, &stack)
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil))
			if got != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler unchanged", got)
			}
			out := buf.String()
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %q", want, out)
				}
			}
			if strings.Contains(out, "panic=") {
				t.Errorf("an abort logged as a panic: %q", out)
			}
		})
	}
}
