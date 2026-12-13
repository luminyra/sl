package sl

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPConfig controls what HTTPMiddleware logs. The zero HTTPConfig is ready
// to use: it logs every request at StatusLevel and no request ID.
type HTTPConfig struct {
	// Level returns the level for a response status. Nil means StatusLevel.
	Level func(status int) slog.Level
	// RequestIDHeader names the request header logged as request.id, such as
	// "X-Request-Id". Empty disables it.
	RequestIDHeader string
	// Skip, when set, reports requests that must not be logged, such as
	// health checks.
	Skip func(r *http.Request) bool
	// ClientIP returns the address logged as request.ip, such as the one a
	// trusted proxy reports. Nil means the host of RemoteAddr, without the
	// port.
	ClientIP func(r *http.Request) string
}

// StatusLevel is the default [HTTPConfig.Level]: Info below 400, Warn for 4xx
// and Error for 5xx and above.
func StatusLevel(status int) slog.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelError
	case status >= http.StatusBadRequest:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

// ServerErrorLevel is an [HTTPConfig.Level] for APIs, where a 4xx answer is
// the service working, such as refusing a wrong password: Info below 500
// and Error for 5xx and above.
func ServerErrorLevel(status int) slog.Level {
	if status >= http.StatusInternalServerError {
		return slog.LevelError
	}
	return slog.LevelInfo
}

// HTTPMiddleware returns net/http middleware that logs one record per request
// to logger with cfg. Query parameters named in [SecretKeys], such as
// access_token, in any case, are logged with "*******" as their value; the
// keys are read when HTTPMiddleware is called. The record is written after
// the handler returns; a
// request whose handler panics is not logged. The pattern that a ServeMux
// inside matched is set on the request too, for middleware outside to read.
// The response writer passed to the handler supports
// [http.ResponseController] through Unwrap.
func HTTPMiddleware(logger *slog.Logger, cfg HTTPConfig) func(http.Handler) http.Handler {
	levelOf := cfg.Level
	if levelOf == nil {
		levelOf = StatusLevel
	}
	clientIP := cfg.ClientIP
	if clientIP == nil {
		clientIP = remoteHost
	}
	secrets := make(map[string]struct{}, len(SecretKeys))
	for _, k := range SecretKeys {
		secrets[strings.ToLower(k)] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.Skip != nil && cfg.Skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			rw := &responseWriter{ResponseWriter: w}
			bag := &requestAttrs{Context: r.Context()}
			inner := r.WithContext(bag)
			next.ServeHTTP(rw, inner)
			// A ServeMux inside sets the pattern on the copy; hand it back
			// to the middleware outside, such as tracing that names spans
			// after it.
			r.Pattern = inner.Pattern

			status := rw.statusCode()
			level := levelOf(status)
			if !logger.Enabled(r.Context(), level) {
				return // skip building attributes for a record nobody keeps
			}
			reqAttrs := make([]slog.Attr, 0, 6)
			reqAttrs = append(reqAttrs, slog.String("method", r.Method), slog.String("path", r.URL.Path))
			if r.URL.RawQuery != "" {
				reqAttrs = append(reqAttrs, slog.String("query", redactQuery(secrets, r.URL.RawQuery)))
			}
			reqAttrs = append(reqAttrs, slog.String("ip", clientIP(r)), slog.String("user_agent", r.UserAgent()))
			if cfg.RequestIDHeader != "" {
				if id := r.Header.Get(cfg.RequestIDHeader); id != "" {
					reqAttrs = append(reqAttrs, slog.String("id", id))
				}
			}
			request := slog.GroupAttrs("request", reqAttrs...)
			response := slog.GroupAttrs("response",
				slog.Int("status", status),
				slog.Int64("bytes", rw.bytes),
				slog.Duration("latency", time.Since(start)),
			)
			if added := bag.take(); len(added) > 0 {
				logger.LogAttrs(r.Context(), level, "http request", append(added, request, response)...)
			} else {
				logger.LogAttrs(r.Context(), level, "http request", request, response)
			}
		})
	}
}

// redactQuery returns the raw query with the values of the parameters in
// secrets replaced by "*******", keeping everything else as it was. It
// allocates only when it replaces a value.
func redactQuery(secrets map[string]struct{}, query string) string {
	var b strings.Builder
	start := 0 // query[start:] is not yet in b
	for rest, offset := query, 0; rest != ""; {
		pair, next, _ := strings.Cut(rest, "&")
		end := offset + len(pair)
		if key, value, ok := strings.Cut(pair, "="); ok && value != "" && containsFold(secrets, unescapeKey(key)) {
			b.WriteString(query[start : end-len(value)])
			b.WriteString("*******")
			start = end
		}
		rest, offset = next, end+1
	}
	if start == 0 {
		return query
	}
	b.WriteString(query[start:])
	return b.String()
}

// unescapeKey decodes a query parameter name, or returns it as is when it
// has nothing to decode or is malformed.
func unescapeKey(key string) string {
	if !strings.ContainsAny(key, "%+") {
		return key
	}
	if k, err := url.QueryUnescape(key); err == nil {
		return k
	}
	return key
}

// remoteHost is the default [HTTPConfig.ClientIP].
func remoteHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// AddRequestAttrs adds attributes to the record that HTTPMiddleware writes
// for the request whose context ctx descends from, such as the caller that
// an inner handler identified. It reports false, and does nothing, when ctx
// belongs to no logged request. It is safe for concurrent use.
func AddRequestAttrs(ctx context.Context, attrs ...slog.Attr) bool {
	bag, ok := ctx.Value(requestAttrsKey{}).(*requestAttrs)
	if !ok {
		return false
	}
	bag.mu.Lock()
	bag.attrs = append(bag.attrs, attrs...)
	bag.mu.Unlock()
	return true
}

type requestAttrsKey struct{}

// requestAttrs collects the attributes added during one request. It is also
// the request's context, which saves allocating a separate one. A handler
// may hand its context to a goroutine that outlives it, hence the mutex.
type requestAttrs struct {
	context.Context
	mu    sync.Mutex
	attrs []slog.Attr
}

func (b *requestAttrs) Value(key any) any {
	if key == (requestAttrsKey{}) {
		return b
	}
	return b.Context.Value(key)
}

// take returns a copy of the attributes added so far, with room for two
// more, or nil when there are none.
func (b *requestAttrs) take() []slog.Attr {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.attrs) == 0 {
		return nil
	}
	out := make([]slog.Attr, len(b.attrs), len(b.attrs)+2)
	copy(out, b.attrs)
	return out
}

// responseWriter records the status code and the number of body bytes.
type responseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *responseWriter) WriteHeader(code int) {
	// Informational 1xx responses may precede the final status.
	if w.status == 0 && code >= http.StatusOK {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets [http.ResponseController] reach the underlying writer.
func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Flush keeps streaming handlers working when they assert [http.Flusher].
func (w *responseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
