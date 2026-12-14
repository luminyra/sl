package sl_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"github.com/luminyra/sl"
)

// stable drops the time and latency attributes so that example output does
// not change between runs.
func stable(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey || a.Key == "latency" {
		return slog.Attr{}
	}
	return a
}

func ExampleChain() {
	text := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: stable})
	alerts := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError, ReplaceAttr: stable})
	logger := slog.New(sl.Chain(slog.NewMultiHandler(text, alerts),
		sl.FormatMiddleware(sl.Redact("password", "token"), sl.FormatErrors()),
		sl.SampleMiddleware(sl.AnyOf(
			sl.LevelAtLeast(slog.LevelError),
			sl.ThresholdSampler(time.Second, 2, nil),
		)),
	))

	logger.Info("customer signed in", "customer", "alice", "password", "example", slog.Group("auth", "token", "abc123"))
	for attempt := range 4 {
		logger.Warn("retrying payment", "attempt", attempt+1)
	}
	logger.Error("payment failed", "err", errors.New("gateway unavailable"))
	// Output:
	// level=INFO msg="customer signed in" customer=alice password=******* auth.token=*******
	// level=WARN msg="retrying payment" attempt=1
	// level=WARN msg="retrying payment" attempt=2
	// level=ERROR msg="payment failed" err.message="gateway unavailable"
	// {"level":"ERROR","msg":"payment failed","err":{"message":"gateway unavailable"}}
}

func ExampleAnyOf() {
	text := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: stable})
	sampler := sl.AnyOf(
		sl.LevelAtLeast(slog.LevelError),       // never drop errors
		sl.ThresholdSampler(time.Hour, 1, nil), // otherwise keep the first record of each message
	)
	logger := slog.New(sl.NewSampleHandler(text, sampler))

	for range 3 {
		logger.Warn("retrying payment")
		logger.Error("payment failed")
	}
	// Output:
	// level=WARN msg="retrying payment"
	// level=ERROR msg="payment failed"
	// level=ERROR msg="payment failed"
	// level=ERROR msg="payment failed"
}

func ExampleHTTPMiddleware() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: stable}))
	handler := sl.HTTPMiddleware(logger, sl.HTTPConfig{})(http.NotFoundHandler())

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders/99", nil))
	// Output: level=WARN msg="http request" request.method=GET request.path=/orders/99 request.ip=192.0.2.1 request.user_agent="" response.status=404 response.bytes=19
}

// A handler that panics is logged as a 500 with the panic value, and the
// panic goes on to the recovery outside. A handler that panics with
// http.ErrAbortHandler is logged as the status it sent, with aborted, not as
// a crash.
func ExampleHTTPMiddleware_panic() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: stable}))
	handler := sl.HTTPMiddleware(logger, sl.HTTPConfig{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boom":
			panic("boom")
		case "/abort":
			fmt.Fprint(w, "partial")
			panic(http.ErrAbortHandler)
		}
	}))
	// serve stands in for the recovery outside the middleware, which answers
	// the request after the middleware re-panics.
	serve := func(path string) {
		defer func() { recover() }()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	serve("/boom")
	serve("/abort")
	// Output:
	// level=ERROR msg="http request" request.method=GET request.path=/boom request.ip=192.0.2.1 request.user_agent="" response.status=500 response.bytes=0 panic=boom
	// level=INFO msg="http request" request.method=GET request.path=/abort request.ip=192.0.2.1 request.user_agent="" response.status=200 response.bytes=7 response.aborted=true
}

func ExampleHTTPMiddleware_custom() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: stable}))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/42", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "paid")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := sl.HTTPMiddleware(logger, sl.HTTPConfig{
		RequestIDHeader: "X-Request-Id",
		Level: func(status int) slog.Level {
			if status == http.StatusNotFound {
				return slog.LevelDebug
			}
			return sl.StatusLevel(status)
		},
		Skip: func(r *http.Request) bool { return r.URL.Path == "/healthz" },
	})(mux)

	for i, path := range []string{"/orders/42", "/orders/99", "/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Request-Id", fmt.Sprintf("req-%d", i+1))
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	// Output:
	// level=INFO msg="http request" request.method=GET request.path=/orders/42 request.ip=192.0.2.1 request.user_agent="" request.id=req-1 response.status=200 response.bytes=4
	// level=DEBUG msg="http request" request.method=GET request.path=/orders/99 request.ip=192.0.2.1 request.user_agent="" request.id=req-2 response.status=404 response.bytes=19
}
